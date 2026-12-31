//go:build linux

package ownedprocess

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
)

// TestParseProcStat handles parenthesized command names and rejects partial or
// malformed records without confusing fields inside comm for process metadata.
func TestParseProcStat(t *testing.T) {
	for _, tc := range []struct {
		name, content string
		state         byte
		ok            bool
	}{
		{"spaces and parentheses", "123 (a b) c) S 1 456 0 0", 'S', true},
		{"zombie", "123 (git) Z 1 456", 'Z', true},
		{"dead", "123 (git) X 1 456", 'X', true},
		{"lowercase dead", "123 (git) x 1 456", 'x', true},
		{"empty", "", 0, false},
		{"missing open", "123 git) S 1 456", 0, false},
		{"missing close", "123 (git S 1 456", 0, false},
		{"missing pid", "(git) S 1 456", 0, false},
		{"bad pid", "abc (git) S 1 456", 0, false},
		{"signed pid", "+123 (git) S 1 456", 0, false},
		{"short", "123 (git) S 1", 0, false},
		{"bad state", "123 (git) SS 1 456", 0, false},
		{"bad parent", "123 (git) S nope 456", 0, false},
		{"bad group", "123 (git) S 1 nope", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pid, state, group, _, ok := parseProcStat(tc.content)
			if ok != tc.ok || (ok && (pid != 123 || state != tc.state || group != 456)) {
				t.Fatalf("parseProcStat(%q) = %d, %c, %d, %v", tc.content, pid, state, group, ok)
			}
		})
	}
}

func TestParseProcStatStartTime(t *testing.T) {
	const rest = " S 1 456 456 0 -1 4194560 100 0 0 0 5 3 0 0 20 0 1 0 777 123456 0"
	for _, comm := range []string{"(codex)", "(tmux: server)", "(a) (b)"} {
		if _, _, _, start, ok := parseProcStat("123 " + comm + rest); !ok || start != "777" {
			t.Errorf("comm %q: start = %q, %t", comm, start, ok)
		}
	}
}

// TestProcProcessLive covers a zombie main thread with a live thread, stopped
// threads, vanished tasks, and unobservable relevant tasks using a fake /proc.
func TestProcProcessLive(t *testing.T) {
	for _, tc := range []struct {
		name, threadState string
		live, wantErr     bool
	}{
		{"live thread", "S", true, false},
		{"zombie thread", "Z", false, false},
		{"dead thread", "X", false, false},
		{"lowercase dead thread", "x", false, false},
		{"malformed thread", "bad", false, true},
		{"vanished task", "", false, false},
		{"unreadable task directory", "unreadable", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if tc.threadState == "unreadable" {
				writeProcFixture(t, root, "123/task", "not a directory")
			} else if tc.threadState != "" {
				writeProcFixture(t, root, "123/task/124/stat", "124 (worker) "+tc.threadState+" 1 456")
				if err := os.MkdirAll(filepath.Join(root, "123/task/125"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			live, err := procProcessLive(root, 123, 'Z')
			if live != tc.live || (err != nil) != tc.wantErr {
				t.Fatalf("zombie leader liveness=%v err=%v", live, err)
			}
		})
	}
	for _, state := range []byte{'S', 'Z', 'X', 'x'} {
		live, err := procProcessLive(t.TempDir(), 123, state)
		if err != nil || live != (state == 'S') {
			t.Fatalf("state %c: live=%v err=%v", state, live, err)
		}
	}
}

// TestScanProcConservativeErrors uses real Getpgid results to distinguish an
// unreadable owned process from unrelated or already vanished processes.
func TestScanProcConservativeErrors(t *testing.T) {
	pid := os.Getpid()
	pgid, err := syscall.Getpgid(pid)
	if err != nil {
		t.Fatal(err)
	}
	const absentPID = 2147483647
	if _, err := syscall.Getpgid(absentPID); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("fixture PID must be absent: %v", err)
	}
	for _, tc := range []struct {
		name, content string
		pid, group    int
		wantErr       bool
	}{
		{"vanished stat", "", absentPID, pgid, false},
		{"vanished relevant stat", "", pid, pgid, false},
		{"malformed vanished", "bad", absentPID, pgid, false},
		{"malformed unrelated", "bad", pid, absentPID, false},
		{"malformed group member", "bad", pid, pgid, true},
		{"malformed moved leader", "bad", pid, pid, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			path := strconv.Itoa(tc.pid)
			if tc.content == "" {
				if err := os.Mkdir(filepath.Join(root, path), 0o700); err != nil {
					t.Fatal(err)
				}
			} else {
				writeProcFixture(t, root, path+"/stat", tc.content)
			}
			leader, group, err := scanProc(root, tc.group, nil, ignoreVanished)
			if leader || group || (err != nil) != tc.wantErr {
				t.Fatalf("scanProc: leader=%v group=%v err=%v", leader, group, err)
			}
		})
	}
	_, _, err = scanProc(filepath.Join(t.TempDir(), "missing"), pgid, nil, ignoreVanished)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing /proc error lost: %v", err)
	}
}

// TestScanProcLiveness checks group membership independently of leader identity,
// including a zombie leader whose remaining thread still holds resources.
func TestScanProcLiveness(t *testing.T) {
	pid := os.Getpid()
	for _, state := range []byte{'S', 'Z', 'X', 'x'} {
		t.Run(string(state), func(t *testing.T) {
			root := t.TempDir()
			writeProcFixture(t, root, strconv.Itoa(pid)+"/stat", fmt.Sprintf("%d (leader) %c 1 %d", pid, state, pid))
			writeProcFixture(t, root, "self/stat", "unrelated")
			leader, group, err := scanProc(root, pid, nil, ignoreVanished)
			if err != nil || leader != (state == 'S') || group != leader {
				t.Fatalf("scanProc: leader=%v group=%v err=%v", leader, group, err)
			}
		})
	}
	root := t.TempDir()
	writeProcFixture(t, root, strconv.Itoa(pid)+"/stat", fmt.Sprintf("%d (leader) Z 1 %d", pid, pid))
	writeProcFixture(t, root, strconv.Itoa(pid)+"/task/124/stat", fmt.Sprintf("124 (thread) S 1 %d", pid))
	leader, group, err := scanProc(root, pid, nil, ignoreVanished)
	if err != nil || !leader || !group {
		t.Fatalf("live zombie leader thread lost: leader=%v group=%v err=%v", leader, group, err)
	}
	writeProcFixture(t, root, strconv.Itoa(pid)+"/stat", fmt.Sprintf("%d (moved leader) S 1 0", pid))
	leader, group, err = scanProc(root, pid, nil, ignoreVanished)
	if err != nil || !leader || group {
		t.Fatalf("moved leader: leader=%v group=%v err=%v", leader, group, err)
	}
	pgid, err := syscall.Getpgid(pid)
	if err != nil {
		t.Fatal(err)
	}
	writeProcFixture(t, root, strconv.Itoa(pid)+"/stat", fmt.Sprintf("%d (member) S 1 %d", pid, pgid))
	leader, group, err = scanProc(root, pgid, nil, ignoreVanished)
	if err != nil || leader != (pid == pgid) || !group {
		t.Fatalf("group member: leader=%v group=%v err=%v", leader, group, err)
	}
}

// Model two /proc listings. A member that appeared and died between them
// could itself have forked after the second listing; without a subreaper,
// a vanished PID during the confirmation pass also forces a retry.
func TestGroupStoppedForkDuringConfirmation(t *testing.T) {
	leaderCmd := exec.Command("/bin/sleep", "30")
	leaderCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := leaderCmd.Start(); err != nil {
		t.Fatal(err)
	}
	pgid := leaderCmd.Process.Pid
	defer func() { _ = leaderCmd.Process.Kill(); _ = leaderCmd.Wait() }()

	member := exec.Command("/bin/sleep", "30")
	member.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: pgid}
	if err := member.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = member.Process.Kill(); _ = member.Wait() }()

	root := t.TempDir()
	zombie := func(pid int, start string) {
		stat := fmt.Sprintf("%d (worker) Z 1 %d %s%s", pid, pgid, strings.Repeat("0 ", 16), start)
		writeProcFixture(t, root, strconv.Itoa(pid)+"/stat", stat)
	}
	zombie(pgid, "1")
	scan := func(id int, dead map[int]string, confirm bool) (bool, bool, error) {
		return scanProc(root, id, dead, ignoreVanished)
	}
	stopped, err := confirmStopped(pgid, func(id int, dead map[int]string, confirm bool) (bool, bool, error) {
		leader, group, err := scan(id, dead, confirm)
		zombie(member.Process.Pid, "2")
		return leader, group, err
	})
	if err != nil || stopped {
		t.Fatalf("late fork: stopped=%v err=%v", stopped, err)
	}
	if stopped, err := confirmStopped(pgid, scan); err != nil || !stopped {
		t.Fatalf("stable group: stopped=%v err=%v", stopped, err)
	}
	// Model a vanished PID during pass 2 without a subreaper: pre-SIGKILL
	// rejects any vanished PID, while post-SIGKILL rejects only a PID already
	// confirmed in pgid that vanishes before its stat file is read.
	for _, tc := range []struct {
		name        string
		vanishedPID int
		killed      bool
		wantStopped bool
	}{
		{"unclassified vanished pre-kill", 2147483647, false, false},
		{"unclassified vanished post-kill", 2147483647, true, true},
		{"group member vanished pre-kill", member.Process.Pid, false, false},
		{"group member vanished post-kill", member.Process.Pid, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caseRoot := t.TempDir()
			writeProcFixture(t, caseRoot, strconv.Itoa(pgid)+"/stat", fmt.Sprintf("%d (worker) Z 1 %d %s1", pgid, pgid, strings.Repeat("0 ", 16)))
			if err := os.Mkdir(filepath.Join(caseRoot, strconv.Itoa(tc.vanishedPID)), 0o700); err != nil {
				t.Fatal(err)
			}
			stopped, err := confirmStopped(pgid, func(id int, dead map[int]string, confirm bool) (bool, bool, error) {
				return scanGroup(caseRoot, id, dead, confirm, tc.killed)
			})
			if err != nil || stopped != tc.wantStopped {
				t.Fatalf("stopped=%v err=%v, want stopped=%v", stopped, err, tc.wantStopped)
			}
		})
	}
	writeProcFixture(t, root, strconv.Itoa(pgid)+"/stat", "bad")
	if _, err := confirmStopped(pgid, scan); err == nil {
		t.Fatal("unobservable leader accepted")
	}
}

// TestRunUnderHostProcessChurn reproduces unrelated short-lived host processes
// exiting during SIGKILL confirmation without child-subreaper retention.
func TestRunUnderHostProcessChurn(t *testing.T) {
	subreaper, err := childSubreaperState()
	if err != nil {
		t.Fatal(err)
	}
	if subreaper != 0 {
		t.Fatalf("expected child subreaper disabled by default, got %d", subreaper)
	}
	churnCtx, stopChurn := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for churnCtx.Err() == nil {
				_ = exec.CommandContext(churnCtx, "/bin/sh", "-c", "/bin/true & /bin/true & /bin/true & wait").Run()
			}
		}()
	}
	defer func() {
		stopChurn()
		wg.Wait()
	}()
	for i := range 20 {
		if err := Run(context.Background(), exec.Command("/bin/true")); err != nil {
			t.Fatalf("healthy exit failed on run %d under host process churn: %v", i, err)
		}
	}
}

// writeProcFixture builds only the stat files needed for an observation case.
func writeProcFixture(t *testing.T, root, name, content string) {
	t.Helper()
	path := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
