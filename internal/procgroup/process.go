package procgroup

import (
	"os"
	"syscall"
)

// Exit is how a child ended. Code is the shell-style exit code: the
// child's status when it exited, 128 plus the signal when a signal ended
// it. Signal is that signal, 0 when the child exited.
type Exit struct {
	Code   int
	Signal int
}

// exitOf decodes a child's siginfo: si_code CLD_EXITED (1 in <sys/wait.h>
// on Darwin and Linux) carries the exit status in si_status, the other
// codes (killed, dumped) the signal.
func exitOf(code, status int32) Exit {
	const cldExited = 1
	if code == cldExited {
		return Exit{Code: int(status)}
	}
	return Exit{Code: 128 + int(status), Signal: int(status)}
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

// Live reports whether process group pgid has a live member (Members).
// An error means the census could not be taken, which callers treat as
// "cannot tell".
func Live(pgid int) (bool, error) {
	pids, err := Members(pgid)
	return len(pids) > 0, err
}
