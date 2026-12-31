//go:build darwin

package ownedprocess

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// darwinZombie is SZOMB from <sys/proc.h>; zombies retain ownership but no
// longer run or hold output.
const darwinZombie = 5

// sysctl observes without forking, so it cannot raise a SIGCHLD that wakes
// observation.
func pidLive(pid int) (bool, error) {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.pid", pid)
	if err != nil {
		return false, fmt.Errorf("observe process %d: %w", pid, err)
	}
	if len(procs) == 0 {
		return false, syscall.ESRCH
	}
	return anyLive(procs, nil), nil
}

// startIdentity reads ps rather than P_starttime. Recorded identities hold the
// locale-dependent ps text, and any other form would make a live process that
// another al version recorded look like a reused PID.
func startIdentity(pid int) string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ps", "-o", "lstart=", "-p", strconv.Itoa(pid)).Output() // #nosec G204 -- numeric PID; fixed argv, no shell.
	if err != nil {
		return ""
	}
	start := strings.TrimSpace(string(out))
	if start == "" {
		return ""
	}
	return "ps:" + start
}

// RetainChildProcesses is a no-op on Darwin, which has no child subreaper.
// Without a subreaper, launchd can reap orphaned descendants between two
// GroupStopped snapshots during natural completion; TerminateGroup therefore
// always escalates to SIGKILL with two-pass confirmation before Wait.
func RetainChildProcesses() (func() error, error) {
	return func() error { return nil }, nil
}

// groupState observes the leader by PID, even if it moved groups, and the
// members of its original group, without reaping.
func groupState(pgid int, dead map[int]string, _, _ bool) (leaderLive, groupLive bool, err error) {
	leader, err := unix.SysctlKinfoProcSlice("kern.proc.pid", pgid)
	if err != nil && !errors.Is(err, syscall.ESRCH) {
		return false, false, fmt.Errorf("observe process %d: %w", pgid, err)
	}
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", pgid)
	if err != nil {
		return false, false, fmt.Errorf("observe owned process group: %w", err)
	}
	return anyLive(leader, dead), anyLive(procs, dead), nil
}

// anyLive reports whether any listed process is not a zombie.
func anyLive(procs []unix.KinfoProc, dead map[int]string) bool {
	for _, proc := range procs {
		if proc.Proc.P_stat != darwinZombie {
			return true
		}
		if dead != nil {
			start := proc.Proc.P_starttime
			dead[int(proc.Proc.P_pid)] = fmt.Sprintf("%d:%d", start.Sec, start.Usec)
		}
	}
	return false
}
