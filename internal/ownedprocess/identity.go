package ownedprocess

import (
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"
)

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

// ObserveIdentity reports whether the recorded process is still alive. A
// zombie or a reused PID proves it has exited. A live PID alone proves nothing.
func ObserveIdentity(pid int, start string) (PIDState, error) {
	state, err := ObservePID(pid)
	if state == PIDZombie {
		return PIDDead, nil
	}
	if state != PIDAlive {
		return state, err
	}
	if start == "" {
		return PIDUnknown, nil
	}
	switch StartIdentity(pid) {
	case start:
		return PIDAlive, nil
	case "":
		return PIDUnknown, nil
	default:
		return PIDDead, nil
	}
}

// ProvenDead reports whether the recorded process is provably gone.
func ProvenDead(pid int, start string) bool {
	state, _ := ObserveIdentity(pid, start)
	return state == PIDDead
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

// Validate rejects a record that could never have identified an owned group.
func (g Group) Validate() error {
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
	if err := g.Validate(); err != nil {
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
	if g.Validate() != nil {
		return false
	}
	current := StartIdentity(g.PID)
	if current == "" || current == g.Start {
		return false
	}
	pgid, err := syscall.Getpgid(g.PID)
	return err == nil && pgid == g.PID
}

// ProvenDead requires both the recorded leader and its group to be gone.
// A replacement leader proves the original group released its ID.
func (g Group) ProvenDead() bool {
	return g.Reused() || (GroupDead(g.PGID) && ProvenDead(g.PID, g.Start))
}

// CheckSignal verifies the leader or confirms it exited while descendants still
// reserve the group ID. An unreadable start identity alone is insufficient.
func (g Group) CheckSignal() error {
	if err := g.Validate(); err != nil {
		return err
	}
	// Once the group is dead, another process may have the leader's PID.
	if GroupDead(g.PGID) {
		return ErrGroupDead
	}
	err := g.Verify()
	if !errors.Is(err, syscall.ESRCH) {
		return err
	}
	if GroupDead(g.PGID) {
		return ErrGroupDead
	}
	// Darwin's getpgid fails for a leader that exited but is not reaped yet.
	if StartIdentity(g.PID) == g.Start {
		return nil
	}
	if state, _ := ObservePID(g.PID); state == PIDDead {
		return nil
	}
	return err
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
	if err := g.Validate(); err != nil {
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
	// Reaping can lag well behind SIGKILL, even for a short TERM grace.
	const killProof = 5 * time.Second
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
