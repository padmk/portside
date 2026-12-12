package supervisor

import (
	"bytes"
	"errors"
	"syscall"

	"golang.org/x/sys/unix"
)

// foreignProcess is a process this daemon did not start, identified by
// its token (holder.go), the kernel's start time to the microsecond: once
// it is gone its pid may belong to another process, which must not
// receive the signals meant for it.
type foreignProcess struct {
	pid   int
	start string
}

// openForeign identifies the live process pid; false when it is gone.
func openForeign(pid int) (*foreignProcess, bool) {
	start := processToken(pid)
	if start == "" {
		return nil, false
	}
	return &foreignProcess{pid: pid, start: start}, true
}

// alive reports whether the process still runs.
func (f *foreignProcess) alive() bool { return processToken(f.pid) == f.start }

// signal sends sig to the process while it is the one identified; the
// check and the kill are microseconds apart.
func (f *foreignProcess) signal(sig syscall.Signal) error {
	if !f.alive() {
		return nil
	}
	if err := syscall.Kill(f.pid, sig); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}

func (f *foreignProcess) close() {}

// processCommand is pid's command name from the kernel's process table
// (p_comm, at most 16 bytes, as ps -o ucomm prints it).
func processCommand(pid int) string {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || kp.Proc.P_pid != int32(pid) {
		return ""
	}
	name := kp.Proc.P_comm[:]
	if i := bytes.IndexByte(name, 0); i >= 0 {
		name = name[:i]
	}
	return string(name)
}
