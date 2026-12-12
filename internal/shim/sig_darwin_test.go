package shim

import (
	"context"
	"os/exec"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/padmk/portside/internal/procgroup"
	"github.com/padmk/portside/internal/shim/core"
)

// dispositions are pid's ignored and blocked signals, bit n-1 for signal
// n. Darwin counts a signal whose default action is to ignore it as
// ignored too.
func dispositions(t *testing.T, pid int) (ignored, blocked uint64) {
	t.Helper()
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		t.Fatal(err)
	}
	return uint64(kp.Proc.P_sigignore), uint64(kp.Proc.P_sigmask)
}

// TestKillOfEndedLeadersGroupIsEmpty: Darwin refuses a signal to a group
// of only the unreaped leader with EPERM; the shim reports the group empty.
func TestKillOfEndedLeadersGroupIsEmpty(t *testing.T) {
	cmd := exec.CommandContext(context.Background(), "/bin/sh", "-c", "exit 0")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Wait() //nolint:errcheck // the reap; the exit was read below
	if _, err := procgroup.WaitUnreaped(cmd.Process.Pid); err != nil {
		t.Fatal(err)
	}
	if got := (&shell{group: procgroup.Of(cmd.Process)}).kill(core.Kill{PGID: cmd.Process.Pid, Sig: core.SigTerm}); got != core.ESRCH {
		t.Fatalf("kill of the ended leader's group = %v, want ESRCH", got)
	}
}
