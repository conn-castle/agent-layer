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

func retainChildProcesses() (func() error, error) {
	prior, err := childSubreaperState()
	if err != nil {
		return nil, err
	}
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		return nil, fmt.Errorf("retain owned child processes: %w", err)
	}
	return func() error {
		if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, uintptr(prior), 0, 0, 0); err != nil {
			return fmt.Errorf("restore owned child subreaper state: %w", err)
		}
		return nil
	}, nil
}

func childSubreaperState() (uint32, error) {
	var state uint32
	_, _, err := unix.Syscall6(unix.SYS_PRCTL, unix.PR_GET_CHILD_SUBREAPER, uintptr(unsafe.Pointer(&state)), 0, 0, 0, 0) // #nosec G103 -- prctl synchronously writes the local 32-bit flag.
	if err != 0 {
		return 0, fmt.Errorf("read owned child subreaper state: %w", err)
	}
	return state, nil
}

func pidLive(pid int) (bool, error) {
	content, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat")) // #nosec G304 -- /proc path built from a numeric PID.
	if err != nil {
		return false, fmt.Errorf("observe process %d (requires /proc): %w", pid, err)
	}
	statPID, state, _, _, ok := parseProcStat(string(content))
	if !ok || statPID != pid {
		return false, fmt.Errorf("observe process %d: malformed stat", pid)
	}
	return procProcessLive("/proc", pid, state)
}

func groupStopped(leader int) (bool, error) {
	return groupStoppedWithReader("/proc", leader, os.ReadFile)
}

// groupStoppedWithReader confirms that the unreaped leader and every member of
// its process group have stopped without reaping. A member can fork after
// ReadDir and exit before its stat is read; requiring the exact same dead
// PID+start-time set across two scans (with retained orphans when subreaper is
// active, or retrying on vanished PIDs otherwise) prevents missing late forks.
func groupStoppedWithReader(root string, leader int, readFile func(string) ([]byte, error)) (bool, error) {
	subreaper, err := childSubreaperState()
	if err != nil {
		return false, err
	}
	dead := make(map[string]bool)
	for pass := 0; pass < 2; pass++ {
		entries, err := os.ReadDir(root)
		if err != nil {
			return false, fmt.Errorf("observe owned process group: %w", err)
		}
		leaderSeen := false
		for _, entry := range entries {
			pid, ok := procPID(entry.Name())
			if !ok {
				continue
			}
			var groupErr error
			if pid != leader {
				var actualGroup int
				actualGroup, groupErr = syscall.Getpgid(pid)
				if errors.Is(groupErr, syscall.ESRCH) {
					if pass == 1 && subreaper == 0 {
						return false, nil
					}
					continue
				}
				if groupErr == nil && actualGroup != leader {
					continue
				}
			}
			content, readErr := readFile(filepath.Join(root, strconv.Itoa(pid), "stat"))
			if pid != leader && processVanished(readErr) {
				if pass == 1 && subreaper == 0 {
					return false, nil
				}
				continue
			}
			statPID, state, pgrp, startTime, parsed := parseProcStat(string(content))
			if readErr != nil || !parsed || statPID != pid {
				if readErr == nil {
					readErr = errors.New("malformed stat")
				}
				return false, fmt.Errorf("observe owned process %d: %w", pid, errors.Join(readErr, groupErr))
			}
			if pid != leader && pgrp != leader {
				continue
			}
			live, err := procProcessLive(root, pid, state)
			if err != nil {
				return false, err
			}
			if live {
				return false, nil
			}
			if startTime == "" {
				return false, fmt.Errorf("observe owned process %d: missing start time in stat", pid)
			}
			leaderSeen = leaderSeen || pid == leader
			identity := strconv.Itoa(pid) + ":" + startTime
			if pass == 0 {
				dead[identity] = true
			} else if !dead[identity] {
				return false, nil
			}
		}
		if !leaderSeen {
			return false, fmt.Errorf("owned process leader %d missing from process table", leader)
		}
	}
	return true, nil
}

// groupState observes the leader and its original group without reaping.
func groupState(pgid int) (leaderLive, groupLive bool, err error) {
	return scanProc("/proc", pgid)
}

// scanProc skips unobservable unrelated processes, but fails closed for members
// of the owned group or an unreaped leader that has moved to another group.
func scanProc(root string, pgid int) (leaderLive, groupLive bool, err error) {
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
		if errors.Is(groupErr, syscall.ESRCH) || (groupErr == nil && actualGroup != pgid && pid != pgid) {
			continue
		}
		content, readErr := os.ReadFile(filepath.Join(root, strconv.Itoa(pid), "stat")) // #nosec G304 -- /proc path built from a numeric PID.
		if processVanished(readErr) {
			continue
		}
		statPID, state, pgrp, _, parsed := parseProcStat(string(content))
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
