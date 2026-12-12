package shim

import (
	"errors"
	"strconv"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/padmk/portside/internal/shim/core"
)

// What this file relies on was observed on Darwin 27.2.0 (Apple Silicon),
// see internal/procgroup/process_darwin.go: an unreaped leader keeps its
// group's id reserved, kern.proc.pgrp lists a group's members with their
// p_stat, and waitid with WNOWAIT reads a child's end without reaping it.

// fdDir lists the descriptors this process holds.
const fdDir = "/dev/fd"

// szomb is a process's p_stat once it has exited and waits to be reaped.
const szomb = 5

// waitLeader blocks until the child pid has ended and returns its exit,
// leaving it unreaped: waitid with WEXITED|WNOWAIT through the raw call,
// with Darwin's LP64 siginfo_t (104 bytes; si_signo, si_errno, si_code,
// si_pid, si_uid, si_status as its first six 32-bit words; P_PID is 1).
func waitLeader(pid int) (core.Exit, error) {
	var data [13]uint64
	for {
		//nolint:staticcheck // x/sys/unix has no waitid wrapper on Darwin
		_, _, errno := unix.Syscall6(unix.SYS_WAITID_NOCANCEL, 1, uintptr(pid),
			uintptr(unsafe.Pointer(&data)), unix.WEXITED|unix.WNOWAIT, 0, 0)
		if errno == unix.EINTR {
			continue
		}
		if errno != 0 {
			return core.Exit{}, errno
		}
		if info := (*[6]int32)(unsafe.Pointer(&data)); info[3] == int32(pid) {
			return decode(info[2], info[5]), nil
		}
	}
}

// members counts the live members of group pgid: kern.proc.pgrp less the
// zombies, so the unreaped leader does not count. Darwin has no scope.
func members(pgid int, _ string) (int, error) {
	pids, err := groupPids(pgid)
	if err != nil {
		return -1, err
	}
	return len(pids), nil
}

// groupPids lists the live members of group pgid.
func groupPids(pgid int) ([]int, error) {
	list, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", pgid)
	if err != nil {
		return nil, err
	}
	var pids []int
	for _, m := range list {
		if m.Eproc.Pgid == int32(pgid) && m.Proc.P_stat != szomb {
			pids = append(pids, int(m.Proc.P_pid))
		}
	}
	return pids, nil
}

// procStart is pid's start time in microseconds since the epoch.
func procStart(pid int) (string, error) {
	start, _, err := procState(pid)
	return start, err
}

// procState is pid's start stamp and whether it has exited unreaped (a
// zombie). A pid no process has fails with ESRCH: kern.proc.pid returns
// no entry for it (the slice call, as the single one reads that as EIO).
func procState(pid int) (start string, zombie bool, err error) {
	list, err := unix.SysctlKinfoProcSlice("kern.proc.pid", pid)
	if err != nil {
		return "", false, err
	}
	if len(list) != 1 || list[0].Proc.P_pid != int32(pid) {
		return "", false, unix.ESRCH
	}
	kp := list[0]
	t := kp.Proc.P_starttime
	return strconv.FormatInt(t.Sec*1_000_000+int64(t.Usec), 10), kp.Proc.P_stat == szomb, nil
}

// placement checks where the shim runs (design section 8.2): Darwin has
// plain launches only.
func placement(spec Spec) (string, error) {
	if spec.Launcher != LaunchPlain {
		return "", errors.New("launcher " + strconv.Quote(spec.Launcher) + " is not available on macOS")
	}
	return "", nil
}

// killScope has nothing to do on Darwin, which has no scope.
func killScope(string) {}

// sockPeerUID is the user id of the process at the other end of the unix
// socket fd (LOCAL_PEERCRED).
func sockPeerUID(fd int) (int, error) {
	cred, err := unix.GetsockoptXucred(fd, unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	if err != nil {
		return -1, err
	}
	return int(cred.Uid), nil
}
