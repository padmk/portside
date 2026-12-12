package shim

import (
	"errors"
	"strconv"

	"golang.org/x/sys/unix"

	"github.com/padmk/portside/internal/procgroup"
)

// What this file relies on was observed on Darwin 27.2.0 (Apple Silicon),
// see internal/procgroup/process_darwin.go: an unreaped leader keeps its
// group's id reserved, kern.proc.pgrp lists a group's members with their
// p_stat, and waitid with WNOWAIT reads a child's end without reaping it.

// fdDir lists the descriptors this process holds.
const fdDir = "/dev/fd"

// members counts the live members of group pgid (procgroup.Members), so
// the unreaped leader does not count. Darwin has no scope.
func members(pgid int, _ string) (int, error) {
	pids, err := procgroup.Members(pgid)
	if err != nil {
		return -1, err
	}
	return len(pids), nil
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
	return strconv.FormatInt(t.Sec*1_000_000+int64(t.Usec), 10), kp.Proc.P_stat == procgroup.ZombieStatus, nil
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
