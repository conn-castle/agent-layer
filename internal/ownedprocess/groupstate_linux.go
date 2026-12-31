//go:build linux

package ownedprocess

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

func childSubreaperState() (uint32, error) {
	var state uint32
	_, _, err := unix.Syscall6(unix.SYS_PRCTL, unix.PR_GET_CHILD_SUBREAPER, uintptr(unsafe.Pointer(&state)), 0, 0, 0, 0) // #nosec G103 -- prctl synchronously writes the local 32-bit flag.
	if err != 0 {
		return 0, fmt.Errorf("read owned child subreaper state: %w", err)
	}
	return state, nil
}

// RetainChildProcesses adopts orphaned descendants until restore is called.
// This process-wide setting assumes a single owner and no other orphan reaper.
func RetainChildProcesses() (func() error, error) {
	state, err := childSubreaperState()
	if err != nil {
		return nil, err
	}
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		return nil, fmt.Errorf("retain owned child processes: %w", err)
	}
	return func() error {
		if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, uintptr(state), 0, 0, 0); err != nil {
			return fmt.Errorf("restore owned child subreaper state: %w", err)
		}
		return nil
	}, nil
}

func pidLive(pid int) (bool, error) {
	state, _, err := readProcStat(pid)
	if err != nil {
		return false, err
	}
	return procProcessLive("/proc", pid, state)
}

// startIdentity is the start time in clock ticks since boot.
func startIdentity(pid int) string {
	_, start, err := readProcStat(pid)
	if err != nil || start == "" {
		return ""
	}
	return "proc:" + start
}

func readProcStat(pid int) (state byte, start string, err error) {
	content, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat")) // #nosec G304 -- /proc path built from a numeric PID.
	if err != nil {
		return 0, "", fmt.Errorf("observe process %d (requires /proc): %w", pid, err)
	}
	statPID, state, _, start, ok := parseProcStat(string(content))
	if !ok || statPID != pid {
		return 0, "", fmt.Errorf("observe process %d: malformed stat", pid)
	}
	return state, start, nil
}

// groupState observes the leader and its original group without reaping.
// During a confirmation pass without child-subreaper retention, a vanished
// non-leader PID conservatively treats the group as still active so a member
// that forked and was reaped by init mid-scan cannot pass confirmation. When
// killed is true (SIGKILL was delivered without error), PIDs that vanish before
// Getpgid observes their group (ESRCH) are ignored so unrelated host churn does
// not veto confirmation; PIDs already seen in pgid that vanish before stat is
// read still force a retry. Because Linux kill(-pgid, SIGKILL) succeeds if any
// member (such as the unreaped leader) is signalable, this accepts the residual
// limitation that an unsignalable (e.g., setuid) descendant forking and being
// reaped before Getpgid on both passes cannot be distinguished from unrelated
// host churn without a subreaper.
func groupState(pgid int, dead map[int]string, confirm, killed bool) (leaderLive, groupLive bool, err error) {
	rejectVanished := false
	if confirm {
		subreaper, err := childSubreaperState()
		if err != nil {
			return false, false, err
		}
		rejectVanished = subreaper == 0
	}
	return scanProc("/proc", pgid, dead, rejectVanished, killed)
}

// scanProc skips unobservable unrelated processes, but fails closed for members
// of the owned group or an unreaped leader that has moved to another group.
func scanProc(root string, pgid int, dead map[int]string, rejectVanished, killed bool) (leaderLive, groupLive bool, err error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return false, false, fmt.Errorf("observe owned process group: %w", err)
	}
	for _, entry := range entries {
		pid, ok := procPID(entry.Name())
		if !ok {
			continue
		}
		// Group lookup avoids opening stat for every unrelated process on a
		// busy host. The unreaped leader is always observed, even if it moved.
		actualGroup, groupErr := syscall.Getpgid(pid)
		if errors.Is(groupErr, syscall.ESRCH) {
			// Linux serializes a group SIGKILL against fork, so afterwards no
			// signalable member can fork a survivor and unrelated host churn is
			// ignored (accepting that unsignalable, e.g. setuid, descendants
			// reaped before Getpgid are indistinguishable from unrelated churn
			// without a subreaper).
			if rejectVanished && !killed && pid != pgid {
				return false, true, nil
			}
			continue
		}
		if groupErr == nil && actualGroup != pgid && pid != pgid {
			continue
		}
		content, readErr := os.ReadFile(filepath.Join(root, strconv.Itoa(pid), "stat")) // #nosec G304 -- /proc path built from a numeric PID.
		if processVanished(readErr) {
			if rejectVanished && pid != pgid {
				return false, true, nil
			}
			continue
		}
		statPID, state, pgrp, start, parsed := parseProcStat(string(content))
		if readErr != nil || !parsed || statPID != pid {
			if readErr == nil {
				readErr = errors.New("malformed stat")
			}
			return false, false, fmt.Errorf("observe owned process %d: %w", pid, errors.Join(readErr, groupErr))
		}
		if pid != pgid && pgrp != pgid {
			continue
		}
		live, err := procProcessLive(root, pid, state)
		if err != nil {
			return false, false, err
		}
		if live {
			leaderLive = leaderLive || pid == pgid
			groupLive = groupLive || pgrp == pgid
		} else if dead != nil {
			if start == "" {
				return false, false, fmt.Errorf("observe owned process %d: missing start time in stat", pid)
			}
			dead[pid] = start
		}
	}
	return leaderLive, groupLive, nil
}

// procProcessLive checks threads only for zombie leaders: a live thread may
// retain output even after the process's main thread has exited.
func procProcessLive(root string, pid int, state byte) (bool, error) {
	if state != 'Z' {
		return processStateLive(state), nil
	}
	taskRoot := filepath.Join(root, strconv.Itoa(pid), "task")
	entries, err := os.ReadDir(taskRoot)
	if processVanished(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("observe owned process threads: %w", err)
	}
	for _, entry := range entries {
		tid, ok := procPID(entry.Name())
		if !ok {
			continue
		}
		content, err := os.ReadFile(filepath.Join(taskRoot, strconv.Itoa(tid), "stat")) // #nosec G304 G703 -- /proc path built from numeric process and thread IDs.
		if processVanished(err) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("observe owned thread %d: %w", tid, err)
		}
		statPID, threadState, _, _, ok := parseProcStat(string(content))
		if !ok || statPID != tid {
			return false, fmt.Errorf("observe owned thread %d: malformed stat", tid)
		}
		if processStateLive(threadState) {
			return true, nil
		}
	}
	return false, nil
}

// processStateLive excludes zombie and dead processes, which retain ownership.
func processStateLive(state byte) bool {
	return state != 'Z' && state != 'X' && state != 'x'
}

// processVanished recognizes races with a process exiting during observation.
func processVanished(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH)
}

// procPID accepts only positive decimal process IDs, excluding other /proc files.
func procPID(value string) (int, bool) {
	if value == "" {
		return 0, false
	}
	for _, digit := range value {
		if digit < '0' || digit > '9' {
			return 0, false
		}
	}
	pid, err := strconv.Atoi(value)
	return pid, err == nil && pid > 0
}

// parseProcStat splits after the last ')' because comm can contain spaces and
// closing parentheses. startTime is empty when fewer than 20 post-comm fields
// are present.
func parseProcStat(content string) (pid int, state byte, pgrp int, startTime string, ok bool) {
	open, close := strings.IndexByte(content, '('), strings.LastIndexByte(content, ')')
	if open < 0 || close <= open {
		return 0, 0, 0, "", false
	}
	pid, ok = procPID(strings.TrimSpace(content[:open]))
	fields := strings.Fields(content[close+1:])
	if !ok || len(fields) < 3 || len(fields[0]) != 1 {
		return 0, 0, 0, "", false
	}
	ppid, parentErr := strconv.Atoi(fields[1])
	pgrp, groupErr := strconv.Atoi(fields[2])
	if parentErr != nil || ppid < 0 || groupErr != nil || pgrp < 0 {
		return 0, 0, 0, "", false
	}
	if len(fields) >= 20 {
		startTime = fields[19]
	}
	return pid, fields[0][0], pgrp, startTime, true
}
