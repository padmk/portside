package supervisor

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// foreignProcess is a process this daemon did not start, held by a pidfd
// where the kernel has them (Linux 5.3 and later): signals through it
// reach that process only, also once its pid belongs to another one.
// Without one, it is identified by its token (holder.go), checked right
// before each signal.
type foreignProcess struct {
	pid   int
	fd    int // the pidfd, -1 for none
	start string
}

// openForeign identifies the live process pid; false when it is gone. The
// pidfd is opened before the token is read: should the pid pass to another
// process in between, the signals still go through the pidfd of the first
// one, which then reach nothing.
func openForeign(pid int) (*foreignProcess, bool) {
	fd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		fd = -1
	}
	start := processToken(pid)
	if start == "" {
		if fd >= 0 {
			_ = unix.Close(fd) // a descriptor done with
		}
		return nil, false
	}
	return &foreignProcess{pid: pid, fd: fd, start: start}, true
}

// alive reports whether the process still runs.
func (f *foreignProcess) alive() bool { return processToken(f.pid) == f.start }

// signal sends sig to the process while it runs.
func (f *foreignProcess) signal(sig syscall.Signal) error {
	if f.fd >= 0 {
		err := unix.PidfdSendSignal(f.fd, sig, nil, 0)
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return err
	}
	if !f.alive() {
		return nil
	}
	if err := syscall.Kill(f.pid, sig); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}

func (f *foreignProcess) close() {
	if f.fd >= 0 {
		_ = unix.Close(f.fd) // a descriptor done with
		f.fd = -1
	}
}

// processCommand is pid's command name (/proc/<pid>/comm, at most 15
// bytes).
func processCommand(pid int) string {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/comm")
	if err != nil {
		return ""
	}
	return strings.TrimSuffix(string(b), "\n")
}
