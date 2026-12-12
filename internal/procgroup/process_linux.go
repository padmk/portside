package procgroup

import (
	"errors"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The Linux side of the process layer follows the rules observed on
// Darwin (process_darwin.go) with Linux's calls: waitid with WNOWAIT, and
// /proc/<pid>/stat for the census (procfs.go). Its behaviour has not been observed on
// a real Linux kernel; it is kept as simple as those rules allow.

// WaitUnreaped blocks until the child pid has ended and returns how it
// ended, leaving it unreaped (a zombie), so its pid and group id stay
// reserved until the caller reaps it. It retries on EINTR; any other error
// (ECHILD once the child was reaped elsewhere) means the end could not be
// read.
//
// waitid with WEXITED|WNOWAIT. unix.Siginfo leaves the union opaque: for
// SIGCHLD, si_pid, si_uid and si_status are its first three 32-bit words,
// after si_signo, si_errno, si_code and the padding that aligns the union
// to a pointer (offset 16 on 64-bit, 12 on 32-bit).
func WaitUnreaped(pid int) (Exit, error) {
	for {
		var info unix.Siginfo
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return Exit{}, err
		}
		child := (*[3]int32)(unsafe.Add(unsafe.Pointer(&info), uintptr(8)+unsafe.Sizeof(uintptr(0))))
		if info.Signo == int32(unix.SIGCHLD) && child[0] == int32(pid) {
			return exitOf(info.Code, child[2]), nil
		}
	}
}

// Proc is this machine's /proc.
var Proc = ProcFS{ReadFile: os.ReadFile, ReadDir: readNames}

func readNames(name string, n int) ([]string, error) {
	dir, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	return dir.Readdirnames(n)
}

// Members lists the live members of process group pgid by the double
// census of /proc (ProcFS.Members).
func Members(pgid int) ([]int, error) { return Proc.Members(pgid) }
