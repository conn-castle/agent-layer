//go:build darwin

package ownedprocess

import (
	"errors"
	"fmt"
	"syscall"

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
	return anyLive(procs), nil
}

// groupState observes the leader by PID, even if it moved groups, and the
// members of its original group, without reaping.
func groupState(pgid int) (leaderLive, groupLive bool, err error) {
	leaderLive, err = PIDLive(pgid)
	if err != nil && !errors.Is(err, syscall.ESRCH) {
		return false, false, err
	}
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", pgid)
	if err != nil {
		return false, false, fmt.Errorf("observe owned process group: %w", err)
	}
	return leaderLive, anyLive(procs), nil
}

func retainChildProcesses() (func() error, error) {
	return func() error { return nil }, nil
}

// groupStopped confirms via two passes over the leader and its original group
// that every member is a zombie and no newly forked member appeared mid-scan.
func groupStopped(leader int) (bool, error) {
	dead := make(map[string]bool)
	for pass := 0; pass < 2; pass++ {
		leaderProcs, err := unix.SysctlKinfoProcSlice("kern.proc.pid", leader)
		if err != nil {
			return false, fmt.Errorf("observe process %d: %w", leader, err)
		}
		if len(leaderProcs) == 0 {
			return false, fmt.Errorf("owned process leader %d missing from process table", leader)
		}
		groupProcs, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", leader)
		if err != nil {
			return false, fmt.Errorf("observe owned process group: %w", err)
		}
		for _, procs := range [][]unix.KinfoProc{leaderProcs, groupProcs} {
			for _, proc := range procs {
				if proc.Proc.P_stat != darwinZombie {
					return false, nil
				}
				identity := fmt.Sprintf("%d:%d:%d", proc.Proc.P_pid, proc.Proc.P_starttime.Sec, proc.Proc.P_starttime.Usec)
				if pass == 0 {
					dead[identity] = true
				} else if !dead[identity] {
					return false, nil
				}
			}
		}
	}
	return true, nil
}

// anyLive reports whether any listed process is not a zombie.
func anyLive(procs []unix.KinfoProc) bool {
	for _, proc := range procs {
		if proc.Proc.P_stat != darwinZombie {
			return true
		}
	}
	return false
}
