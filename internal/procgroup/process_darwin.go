package procgroup

import (
	"errors"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// What this file relies on was observed on Darwin 27.2.0 (Apple Silicon);
// the raw output is testdata/osprobe-darwin-arm64.txt:
//
//   - a zombie leader keeps its pid and its process group's id reserved
//     until it is reaped, so a signal to the group can reach no other
//     program while the zombie is kept;
//   - kill(-pgid, 0) answers EPERM, not ESRCH, while only the zombie is
//     left, so signal errors cannot tell an empty group;
//   - sysctl kern.proc.pgrp lists the group's members with their p_stat,
//     which tells a zombie (SZOMB) from a live member;
//   - waitid with WNOHANG|WNOWAIT reads an ended child's status as often
//     as asked without reaping it, and kqueue's NOTE_EXIT reports the end
//     and leaves the child waitable.

// ZombieStatus is a process's p_stat when it has exited and waits to be reaped
// (SZOMB in <sys/proc.h>).
const ZombieStatus int8 = 5

// exitStatus reads the end of the child pid without reaping it: waitid
// with WNOHANG and WNOWAIT, through the raw call with Darwin's LP64
// siginfo_t (104 bytes; si_signo, si_errno, si_code, si_pid, si_uid,
// si_status as its first six 32-bit words; P_PID is 1).
func exitStatus(pid int) (code int, ended bool, err error) {
	var data [13]uint64
	for {
		//nolint:staticcheck // x/sys/unix has no waitid wrapper on Darwin; this raw call is the one observed (testdata/osprobe-darwin-arm64.txt)
		_, _, errno := unix.Syscall6(unix.SYS_WAITID_NOCANCEL, 1, uintptr(pid),
			uintptr(unsafe.Pointer(&data)), unix.WEXITED|unix.WNOHANG|unix.WNOWAIT, 0, 0)
		if errno == unix.EINTR {
			continue
		}
		if errno != 0 {
			return 0, false, errno
		}
		break
	}
	info := (*[6]int32)(unsafe.Pointer(&data))
	if info[3] != int32(pid) {
		return 0, false, nil // still running
	}
	return siginfoCode(info[2], info[5]), true, nil
}

// exitWait returns the exit code once the child pid has ended, leaving it
// a zombie: a kqueue's NOTE_EXIT reports the end, and exitStatus reads the
// code. A child that ended before the watch began is reported at once or
// not found (ESRCH); either ends the wait. Other failures fall back to
// looking every 100 ms.
func exitWait(pid int) int {
	kq, err := unix.Kqueue()
	if err == nil {
		waitExitEvent(kq, pid)
		_ = unix.Close(kq) // a descriptor done with
	}
	for {
		code, ended, err := exitStatus(pid)
		switch {
		case ended:
			return code
		case errors.Is(err, unix.ECHILD):
			return -1 // reaped elsewhere: the code is lost
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// waitExitEvent waits on kq for pid's NOTE_EXIT, or returns at once when
// the watch cannot be set up (the caller then polls).
func waitExitEvent(kq, pid int) {
	change := []unix.Kevent_t{{Ident: uint64(pid), Filter: unix.EVFILT_PROC, Flags: unix.EV_ADD | unix.EV_ONESHOT, Fflags: unix.NOTE_EXIT}}
	out := make([]unix.Kevent_t, 1)
	for {
		n, err := unix.Kevent(kq, change, out, nil)
		switch {
		case errors.Is(err, unix.EINTR):
			continue
		case err != nil:
			return
		case n == 0:
			continue
		case out[0].Flags&unix.EV_ERROR != 0, out[0].Fflags&unix.NOTE_EXIT != 0:
			return
		}
		change = nil // registered: wait for the exit
	}
}

// Live reports whether process group pgid has a member that is not a
// zombie: a census from sysctl kern.proc.pgrp. An error means the census
// could not be taken, which callers treat as "cannot tell".
func Live(pgid int) (bool, error) {
	members, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", pgid)
	if err != nil {
		return false, err
	}
	for _, m := range members {
		if m.Eproc.Pgid == int32(pgid) && m.Proc.P_stat != ZombieStatus {
			return true, nil
		}
	}
	return false, nil
}
