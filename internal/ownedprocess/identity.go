package ownedprocess

import (
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"
)

// groupKillProof bounds the wait for a killed group to disappear. A loaded
// kernel or a slow reaper can leave it visible well after SIGKILL.
const groupKillProof = 5 * time.Second

// Dispatch reports these errors and the ones below to users, so they name the
// provider that owns the group.
var (
	// ErrGroupDead reports that no process remains in the group.
	ErrGroupDead = errors.New("provider process group is already dead")
	// ErrGroupIdentityMismatch reports that the recorded IDs now belong to
	// another process, which must not be signaled.
	ErrGroupIdentityMismatch = errors.New("provider process group ownership identity no longer matches")
)

// PIDState is a point-in-time observation of one process ID.
type PIDState string

// Dispatch persists these values.
const (
	PIDAlive   PIDState = "alive"
	PIDZombie  PIDState = "zombie"
	PIDDead    PIDState = "dead"
	PIDUnknown PIDState = "unknown"
)

// ObservePID reports the state of a process that need not be a child.
func ObservePID(pid int) (PIDState, error) {
	if pid == 0 {
		return PIDUnknown, nil
	}
	live, err := PIDLive(pid)
	switch {
	case err == nil && live:
		return PIDAlive, nil
	case err == nil:
		return PIDZombie, nil
	case errors.Is(err, os.ErrNotExist), errors.Is(err, syscall.ESRCH):
		// A missing /proc entry may mean the process is hidden or /proc
		// is unavailable. Confirm that the PID is gone before reconciling.
		killErr := syscall.Kill(pid, 0)
		if errors.Is(killErr, syscall.ESRCH) {
			return PIDDead, nil
		}
		err = errors.Join(err, killErr)
	}
	return PIDUnknown, fmt.Errorf("cannot determine liveness of PID %d: %w", pid, err)
}

// StartIdentity returns when a process started, or "" if that is unavailable.
// Together with the PID it identifies the process across restarts, even after
// the PID is reused. Recorded identities are compared by other al versions, so
// their format must not change.
func StartIdentity(pid int) string {
	if pid <= 0 {
		return ""
	}
	return startIdentity(pid)
}

// Ownership says whether a recorded process is still the one that was recorded.
type Ownership string

// An owned process is provably the recorded one and a dead one is provably
// gone. Anything else is unknown, for example when identities are unavailable.
const (
	OwnershipOwned   Ownership = "owned"
	OwnershipDead    Ownership = "dead"
	OwnershipUnknown Ownership = "unknown"
)

// ObserveOwnership checks a recorded PID and start identity. A live PID with a
// different start identity was reused, so the recorded process is dead.
func ObserveOwnership(pid int, start string) (Ownership, error) {
	state, err := ObservePID(pid)
	switch state {
	case PIDDead, PIDZombie:
		return OwnershipDead, nil
	case PIDAlive:
		if start != "" {
			current := StartIdentity(pid)
			switch {
			case current == start:
				return OwnershipOwned, nil
			case current != "":
				return OwnershipDead, nil
			}
		}
	}
	return OwnershipUnknown, err
}

// ProvenDead reports whether the recorded process is provably gone.
func ProvenDead(pid int, start string) bool {
	ownership, _ := ObserveOwnership(pid, start)
	return ownership == OwnershipDead
}

// Group is a recorded process group. Unlike the leader passed to
// TerminateGroup, its leader may belong to another process or be reaped already.
type Group struct {
	PID   int // leader
	PGID  int
	Start string // the leader's StartIdentity
}

// GroupDead reports whether no process, including a zombie, holds the group ID.
func GroupDead(pgid int) bool {
	if pgid <= 0 {
		return true
	}
	return errors.Is(syscall.Kill(-pgid, 0), syscall.ESRCH)
}

// validate rejects a record that could never have identified an owned group.
func (g Group) validate() error {
	if g.PID <= 0 || g.PGID <= 0 || g.Start == "" {
		return errors.New("provider process group has incomplete ownership identity")
	}
	if g.PID != g.PGID {
		return fmt.Errorf("%w: pid %d, recorded group %d", ErrGroupIdentityMismatch, g.PID, g.PGID)
	}
	return nil
}

// Verify succeeds only while the leader is present with the recorded start
// identity and group. A verified group stays safe to signal after its leader
// exits, because descendants reserve the group ID until they also exit.
func (g Group) Verify() error {
	if err := g.validate(); err != nil {
		return err
	}
	current := StartIdentity(g.PID)
	if current == "" {
		return fmt.Errorf("read provider process group: %w", syscall.ESRCH)
	}
	if current != g.Start {
		return ErrGroupIdentityMismatch
	}
	pgid, err := syscall.Getpgid(g.PID)
	if err != nil {
		return fmt.Errorf("read provider process group: %w", err)
	}
	if pgid != g.PGID {
		return fmt.Errorf("%w: pid %d, recorded group %d, live group %d", ErrGroupIdentityMismatch, g.PID, g.PGID, pgid)
	}
	return nil
}

// Reused proves that a live group leader is a different process. A PID cannot
// be allocated again while its original process group still reserves that ID.
// Never signal the new owner's group.
func (g Group) Reused() bool {
	if g.PID <= 0 || g.PID != g.PGID || g.Start == "" {
		return false
	}
	current := StartIdentity(g.PID)
	if current == "" || current == g.Start {
		return false
	}
	pgid, err := syscall.Getpgid(g.PID)
	return err == nil && pgid == g.PID
}

// CheckSignal proves it is still safe to signal this process group.
// A live leader must match the recorded start identity. After that leader
// becomes a zombie or is reaped, descendants keep the process-group ID
// reserved until they exit, so a still-live group is safe to signal. A live
// replacement leader with a different start identity must not be signaled, nor
// may a group whose recorded identity is incomplete.
func (g Group) CheckSignal() error {
	if err := g.validate(); err != nil {
		return err
	}
	if g.Reused() {
		return ErrGroupIdentityMismatch
	}
	if GroupDead(g.PGID) {
		return ErrGroupDead
	}
	current := StartIdentity(g.PID)
	switch {
	case current == g.Start:
		if pidZombie(g.PID) {
			return nil
		}
		err := g.Verify()
		if errors.Is(err, syscall.ESRCH) {
			// The leader exited after its start identity was read.
			if GroupDead(g.PGID) {
				return ErrGroupDead
			}
			if pidZombie(g.PID) {
				return nil
			}
			if after := StartIdentity(g.PID); after == "" {
				return nil
			} else if after != g.Start {
				return ErrGroupIdentityMismatch
			}
		}
		return err
	case current != "":
		return ErrGroupIdentityMismatch
	default:
		if GroupDead(g.PGID) {
			return ErrGroupDead
		}
		if current := StartIdentity(g.PID); current != "" && current != g.Start {
			return ErrGroupIdentityMismatch
		}
		return nil
	}
}

func pidZombie(pid int) bool {
	state, _ := ObservePID(pid)
	return state == PIDZombie
}

// Signal signals the group once CheckSignal allows it. A dead group is a no-op.
func (g Group) Signal(sig syscall.Signal) error {
	if err := g.CheckSignal(); err != nil {
		if errors.Is(err, ErrGroupDead) {
			return nil
		}
		return err
	}
	return signalGroup(g.PGID, sig)
}

// Terminate sends SIGTERM, escalates to SIGKILL after grace, and returns nil
// only once the group is proven dead. If the leader is this process's child,
// the caller must reap it concurrently because a zombie keeps the group alive.
func (g Group) Terminate(grace time.Duration) error {
	return g.terminate(grace, groupKillProof)
}

func (g Group) terminate(grace, killProof time.Duration) error {
	if err := g.validate(); err != nil {
		return err
	}
	var signalErr error
	if err := g.Signal(syscall.SIGTERM); err != nil {
		if errors.Is(err, ErrGroupIdentityMismatch) {
			return err
		}
		// Darwin can report EPERM for a group containing only zombies.
		// Reaping runs concurrently, so retain the error but still allow the
		// bounded death-proof window. A signal error alone is not that proof.
		signalErr = fmt.Errorf("send SIGTERM to provider process group: %w", err)
	}
	if awaitGroupDead(g.PGID, grace) {
		return nil
	}
	if err := g.Signal(syscall.SIGKILL); err != nil {
		if errors.Is(err, ErrGroupIdentityMismatch) {
			return errors.Join(signalErr, err)
		}
		signalErr = errors.Join(signalErr, fmt.Errorf("send SIGKILL to provider process group after %s grace: %w", grace, err))
	}
	if awaitGroupDead(g.PGID, killProof) {
		return nil
	}
	return errors.Join(signalErr, fmt.Errorf("provider process group %d remained live %s after SIGKILL", g.PGID, killProof))
}

func awaitGroupDead(pgid int, limit time.Duration) bool {
	deadline := time.Now().Add(limit)
	for !GroupDead(pgid) {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(stopPollInterval)
	}
	return true
}
