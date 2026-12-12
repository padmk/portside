package supervisor

import (
	"fmt"
	"syscall"
	"time"
)

// killWait bounds the wait for a process group after SIGKILL: its leader
// reaped (wait gives the last output up to 2 s to drain first) and no
// member left. A group still present then is reported, not waited for.
const killWait = 5 * time.Second

// groupSurvivedError is a process group still present after SIGKILL and
// killWait, such as one whose member hangs in the kernel.
type groupSurvivedError struct{ pgid int }

func (e groupSurvivedError) Error() string {
	return fmt.Sprintf("process group %d is still present after SIGKILL", e.pgid)
}

// Terminate signals a process group and escalates until the leader and
// every other member have exited, so a restart never finds the port taken
// by a child that was still shutting down.
func Terminate(pgid int, done <-chan struct{}, grace time.Duration) {
	_ = terminate(hostSystem{}, pgid, done, grace)
}

// terminate ends group pgid, whose leader's end closes done: SIGINT, then
// SIGTERM after grace, then SIGKILL 3 s later. Every wait has a deadline
// of sys's: a group still present killWait after the SIGKILL is a
// groupSurvivedError.
func terminate(sys system, pgid int, done <-chan struct{}, grace time.Duration) error {
	if pgid <= 1 {
		// -0 is this daemon's own group and -1 every process it may signal.
		return nil
	}
	if grace <= 0 {
		grace = 10 * time.Second
	}
	_ = sys.signalGroup(pgid, syscall.SIGINT)
	if waitGroup(sys, pgid, done, grace) {
		return nil
	}
	_ = sys.signalGroup(pgid, syscall.SIGTERM)
	if waitGroup(sys, pgid, done, 3*time.Second) {
		return nil
	}
	_ = sys.signalGroup(pgid, syscall.SIGKILL)
	if waitGroup(sys, pgid, done, killWait) {
		return nil
	}
	return groupSurvivedError{pgid: pgid}
}

// waitGroup waits up to d for the leader to be reaped and the group to empty.
func waitGroup(sys system, pgid int, done <-chan struct{}, d time.Duration) bool {
	deadline := sys.after(d)
	select {
	case <-done:
	case <-deadline:
		return false
	}
	return groupGone(sys, pgid, deadline)
}

// reapGroup ends the members a leader that exited on its own left in its
// group: SIGTERM, then SIGKILL to those still there after 2 s. It returns
// once the group is gone, true, or false when it is still present 2 s
// after the SIGKILL.
func reapGroup(sys system, pgid int) bool {
	if pgid <= 1 || sys.signalGroup(pgid, 0) != nil {
		return true
	}
	_ = sys.signalGroup(pgid, syscall.SIGTERM)
	if groupGone(sys, pgid, sys.after(2*time.Second)) {
		return true
	}
	_ = sys.signalGroup(pgid, syscall.SIGKILL)
	return groupGone(sys, pgid, sys.after(2*time.Second))
}

// groupGone reports whether group pgid empties before deadline fires.
func groupGone(sys system, pgid int, deadline <-chan time.Time) bool {
	for sys.signalGroup(pgid, 0) == nil {
		select {
		case <-deadline:
			return false
		case <-time.After(50 * time.Millisecond):
		}
	}
	return true
}
