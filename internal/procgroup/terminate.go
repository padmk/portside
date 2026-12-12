package procgroup

import (
	"errors"
	"fmt"
	"os/exec"
	"syscall"
	"time"
)

// WaitBounded waits for cmd, started as the leader of its own process
// group (Setpgid), to exit, and returns cmd.Wait's error. When it has not
// exited within timeout, it ends the whole group first, the way a server
// is stopped: SIGINT, then SIGTERM after grace, then SIGKILL 3 s later,
// each followed by a wait for the leader and every other member to be
// gone; timedOut is then true. The leader is reaped only after the last
// signal, so no signal reaches a group whose id another program got.
func WaitBounded(cmd *exec.Cmd, timeout, grace time.Duration) (err error, timedOut bool) {
	pid := cmd.Process.Pid
	group := Of(cmd.Process)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		// Only the end matters here, not how. ECHILD means the child was
		// reaped elsewhere, so it has ended too; any other failure leaves
		// the child ours, and the wait is tried again.
		for {
			_, err := WaitUnreaped(pid)
			if err == nil || errors.Is(err, syscall.ECHILD) {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
	}()
	select {
	case <-ended:
	case <-time.After(timeout):
		timedOut = true
		if !endGroup(group, ended, grace) {
			select {
			case <-ended:
			default:
				// The leader survived SIGKILL (stuck in the kernel): it is
				// reaped whenever it ends, without holding the caller.
				go func() { _ = cmd.Wait() }()
				return fmt.Errorf("process group %d is still present after SIGKILL", pid), true
			}
		}
	}
	return cmd.Wait(), timedOut
}

// endGroup ends group g, whose unreaped leader's end closes ended:
// SIGINT, SIGTERM after grace, SIGKILL 3 s later, each followed by a wait
// until the leader has ended and a census finds no other member. It
// returns false when the group is still there 5 s after the SIGKILL.
func endGroup(g Child, ended <-chan struct{}, grace time.Duration) bool {
	if g.pgid <= 1 {
		// -0 is this daemon's own group and -1 every process it may signal.
		return true
	}
	if grace <= 0 {
		grace = 10 * time.Second
	}
	for _, step := range []struct {
		sig  syscall.Signal
		wait time.Duration
	}{{syscall.SIGINT, grace}, {syscall.SIGTERM, 3 * time.Second}, {syscall.SIGKILL, 5 * time.Second}} {
		// A failed signal is not reported: it finds a group that ended
		// meanwhile, and either way the census below decides.
		_ = Signal(g, step.sig)
		if groupEnded(g.pgid, ended, time.Now().Add(step.wait)) {
			return true
		}
	}
	return false
}

// groupEnded waits until deadline for the leader's end (ended) and a
// census of group pgid that finds no live member; a census that fails is
// no answer, and the wait goes on.
func groupEnded(pgid int, ended <-chan struct{}, deadline time.Time) bool {
	for {
		select {
		case <-ended:
			if live, err := Live(pgid); err == nil && !live {
				return true
			}
		default:
		}
		left := time.Until(deadline)
		if left <= 0 {
			return false
		}
		time.Sleep(min(left, 50*time.Millisecond))
	}
}
