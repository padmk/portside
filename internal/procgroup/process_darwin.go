package procgroup

import (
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
//   - waitid with WNOWAIT reads an ended child's status as often as asked
//     without reaping it.

// ZombieStatus is a process's p_stat when it has exited and waits to be reaped
// (SZOMB in <sys/proc.h>).
const ZombieStatus int8 = 5

// WaitUnreaped blocks until the child pid has ended and returns how it
// ended, leaving it unreaped (a zombie), so its pid and group id stay
// reserved until the caller reaps it. It retries on EINTR; any other error
// (ECHILD once the child was reaped elsewhere) means the end could not be
// read.
//
// waitid with WEXITED|WNOWAIT through the raw call, as x/sys/unix has no
// wrapper on Darwin, with Darwin's LP64 siginfo_t (104 bytes; si_signo,
// si_errno, si_code, si_pid, si_uid, si_status as its first six 32-bit
// words; P_PID is 1).
func WaitUnreaped(pid int) (Exit, error) {
	const pPID = 1
	for {
		var data [13]uint64
		//nolint:staticcheck // x/sys/unix has no waitid wrapper on Darwin; this raw call is the one observed (testdata/osprobe-darwin-arm64.txt)
		_, _, errno := unix.Syscall6(unix.SYS_WAITID_NOCANCEL, pPID, uintptr(pid),
			uintptr(unsafe.Pointer(&data)), unix.WEXITED|unix.WNOWAIT, 0, 0)
		if errno == unix.EINTR {
			continue
		}
		if errno != 0 {
			return Exit{}, errno
		}
		if info := (*[6]int32)(unsafe.Pointer(&data)); info[3] == int32(pid) {
			return exitOf(info[2], info[5]), nil
		}
	}
}

// Members lists the live members of process group pgid: a census from
// sysctl kern.proc.pgrp, zombies left out (a Darwin process turns SZOMB
// only once all its threads have ended). An error means the census could
// not be taken ("cannot tell", never "empty").
func Members(pgid int) ([]int, error) {
	list, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", pgid)
	if err != nil {
		return nil, err
	}
	var pids []int
	for _, m := range list {
		if m.Eproc.Pgid == int32(pgid) && m.Proc.P_stat != ZombieStatus {
			pids = append(pids, int(m.Proc.P_pid))
		}
	}
	return pids, nil
}
