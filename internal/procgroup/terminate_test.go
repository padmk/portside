package procgroup

import (
	"bufio"
	"io"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

func requireGroupRunning(t *testing.T, pgid int) {
	t.Helper()
	if syscall.Kill(-pgid, 0) != nil {
		t.Fatal("process group is not running")
	}
}

// requireGroupGone accepts EPERM too: macOS reports it for a group whose
// only members are zombies waiting for launchd to reap them.
func requireGroupGone(t *testing.T, pgid int) {
	t.Helper()
	if err := syscall.Kill(-pgid, 0); err != syscall.ESRCH && err != syscall.EPERM {
		t.Errorf("process group %d still exists after its end (kill -0: %v)", pgid, err)
	}
}

// startBounded runs script in its own process group, as WaitBounded's
// callers do, and returns once the script printed "ready" (its traps and
// children are in place). Nothing waits for it: WaitBounded does.
func startBounded(t *testing.T, script string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("sh", "-c", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	out, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout = w
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	t.Cleanup(func() { out.Close() })
	ready := make(chan struct{})
	go func() {
		if line, _ := bufio.NewReader(out).ReadString('\n'); line == "ready\n" {
			close(ready)
		}
		_, _ = io.Copy(io.Discard, out)
	}()
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Wait()
		}
	})
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("the script did not report ready")
	}
	return cmd
}

// boundedEnd lets cmd run for a moment, then ends its group with grace as
// WaitBounded does, and checks that the leader was reaped afterwards.
func boundedEnd(t *testing.T, cmd *exec.Cmd, grace time.Duration) {
	t.Helper()
	if _, timedOut := WaitBounded(cmd, 50*time.Millisecond, grace); !timedOut {
		t.Fatal("the command ended before its group was ended")
	}
	if cmd.ProcessState == nil {
		t.Error("leader was not reaped")
	}
}

func TestWaitBoundedIgnoredInterrupt(t *testing.T) {
	// The leader and its children ignore SIGINT, so SIGTERM is needed.
	cmd := startBounded(t, "trap '' INT; sleep 60 & sleep 60 & echo ready; wait")
	pgid := cmd.Process.Pid
	requireGroupRunning(t, pgid)
	start := time.Now()
	boundedEnd(t, cmd, 200*time.Millisecond)
	requireGroupGone(t, pgid)
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("ending the group took %v", d)
	}
}

func TestWaitBoundedChildOutlivesLeader(t *testing.T) {
	// The leader dies on SIGINT; its background child ignores it.
	cmd := startBounded(t, `sh -c "trap '' INT; echo ready; exec sleep 60" & wait`)
	pgid := cmd.Process.Pid
	requireGroupRunning(t, pgid)
	start := time.Now()
	boundedEnd(t, cmd, 200*time.Millisecond)
	requireGroupGone(t, pgid)
	if d := time.Since(start); d < 200*time.Millisecond {
		t.Errorf("WaitBounded returned after %v, before the leftover child was signalled", d)
	}
}

func TestWaitBoundedGracefulExit(t *testing.T) {
	// SIGINT ends the whole group, so nothing waits for the grace period.
	cmd := startBounded(t, "echo ready; exec sleep 60")
	pgid := cmd.Process.Pid
	requireGroupRunning(t, pgid)
	start := time.Now()
	boundedEnd(t, cmd, 5*time.Second)
	requireGroupGone(t, pgid)
	if d := time.Since(start); d > time.Second {
		t.Errorf("WaitBounded took %v for a group that exits on SIGINT", d)
	}
}

func TestWaitBoundedAlreadyExited(t *testing.T) {
	cmd := startBounded(t, "echo ready; exit 3")
	start := time.Now()
	err, timedOut := WaitBounded(cmd, 5*time.Second, 200*time.Millisecond)
	if timedOut || err == nil {
		t.Errorf("a command that exited by itself: err %v, timed out %v", err, timedOut)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("WaitBounded took %v for a finished command", d)
	}
	requireGroupGone(t, cmd.Process.Pid)
}

func TestWaitBoundedIgnoredTermNeedsKill(t *testing.T) {
	if testing.Short() {
		t.Skip("waits out the fixed SIGTERM grace period")
	}
	cmd := startBounded(t, "trap '' INT TERM; sleep 60 & sleep 60 & echo ready; wait")
	pgid := cmd.Process.Pid
	requireGroupRunning(t, pgid)
	boundedEnd(t, cmd, 200*time.Millisecond)
	requireGroupGone(t, pgid)
}
