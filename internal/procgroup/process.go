package procgroup

import (
	"os"
	"syscall"
)

// The platform implementations observe a child's exit without reaping it,
// so its zombie keeps the process group ID from being reused.

// siginfoCode is the shell-style exit code of a child's siginfo: its
// status for CLD_EXITED, 128 plus the signal for one a signal ended.
func siginfoCode(code, status int32) int {
	const cldExited = 1 // CLD_EXITED in <sys/wait.h> on Darwin and Linux
	if code == cldExited {
		return int(status)
	}
	return 128 + int(status)
}

// Child is the process group of a child this process started as the
// leader of a group of its own (Setpgid or Setsid) and has not reaped:
// while its leader is an unreaped child, the group id cannot pass to
// another program, so a signal to it reaches only that group. Of is the
// only way to make one (the groupsignal analyzer checks it).
type Child struct{ pgid int }

// Of is the group of the started child p. The caller holds p unreaped for
// as long as it signals the group.
func Of(p *os.Process) Child { return Child{pgid: p.Pid} }

// ID is the group's id.
func (c Child) ID() int { return c.pgid }

// Signal sends sig to the group of c. It is the one place that signals a
// process group. Its error says nothing about whether the group is empty:
// Live does.
func Signal(c Child, sig syscall.Signal) error {
	if c.pgid <= 1 {
		// -0 is this process's own group and -1 every process it may signal.
		return syscall.ESRCH
	}
	return syscall.Kill(-c.pgid, sig)
}
