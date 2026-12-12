package procgroup

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// The Linux side of the process layer follows the rules observed on
// Darwin (process_darwin.go) with Linux's calls: waitid with WNOWAIT, and
// /proc/<pid>/stat for the census. Its behaviour has not been observed on
// a real Linux kernel; it is kept as simple as those rules allow.

// exitStatus reads the end of the child pid without reaping it: waitid
// with WNOHANG and WNOWAIT. For SIGCHLD, si_pid, si_uid and si_status
// follow si_signo, si_errno, si_code and the padding to the union.
func exitStatus(pid int) (code int, ended bool, err error) {
	var info unix.Siginfo
	for {
		err = unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOHANG|unix.WNOWAIT, nil)
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	if err != nil {
		return 0, false, err
	}
	return childStatus(&info, pid)
}

func childStatus(info *unix.Siginfo, pid int) (int, bool, error) {
	child := (*[3]int32)(unsafe.Add(unsafe.Pointer(info), uintptr(8)+unsafe.Sizeof(uintptr(0))))
	if info.Signo != int32(unix.SIGCHLD) || child[0] != int32(pid) {
		return 0, false, nil // still running
	}
	return siginfoCode(info.Code, child[2]), true, nil
}

// exitWait returns the exit code once the child pid has ended, leaving it
// a zombie: waitid with WNOWAIT. ECHILD, which only a reap elsewhere could
// cause, ends the wait with an unknown code.
func exitWait(pid int) int {
	for {
		var info unix.Siginfo
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		switch {
		case err == nil:
			if code, ended, _ := childStatus(&info, pid); ended {
				return code
			}
		case errors.Is(err, unix.ECHILD):
			return -1
		case errors.Is(err, unix.EINTR):
			continue
		}
		time.Sleep(100 * time.Millisecond) // retried: the child is still ours
	}
}

// procScanLimit bounds the entries of /proc one census reads.
const procScanLimit = 1 << 17

// Live reports whether process group pgid has a member that is not a
// zombie: a census of /proc/<pid>/stat. An error means the census could
// not be taken, which callers treat as "cannot tell".
//
// One census is not a snapshot, unlike Darwin's sysctl: a listed member
// can start a child and exit before its stat is read, and the child,
// started after the listing, is not in it. So the group is empty only
// when a second census, listed after the first ended, finds no member
// either: such a child was started before the first census read its
// parent, so it is in the second listing. A group whose members keep
// doing this, one listed member exiting after starting a child in each
// of the two censuses, still reads as empty.
func Live(pgid int) (bool, error) { return groupLiveAfter(pgid, nil) }

// groupLiveAfter is Live, calling listed (when not nil) after each
// listing of /proc.
func groupLiveAfter(pgid int, listed func()) (bool, error) {
	for range 2 {
		if live, err := groupCensus(pgid, listed); err != nil || live {
			return live, err
		}
	}
	return false, nil
}

// groupCensus is one census of group pgid.
func groupCensus(pgid int, listed func()) (bool, error) {
	dir, err := os.Open("/proc")
	if err != nil {
		return false, err
	}
	defer dir.Close()
	names, err := dir.Readdirnames(procScanLimit)
	if err != nil {
		return false, err
	}
	if len(names) == procScanLimit {
		return false, errors.New("too many processes to take a census of")
	}
	if listed != nil {
		listed()
	}
	want := strconv.Itoa(pgid)
	for _, name := range names {
		if _, err := strconv.Atoi(name); err != nil {
			continue
		}
		data, err := os.ReadFile("/proc/" + name + "/stat")
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ESRCH) {
			continue // exited between the listing and the read
		}
		if errors.Is(err, os.ErrPermission) {
			// Another account's process under hidepid: not one of the
			// group's, whose members all run as this daemon's user.
			continue
		}
		if err != nil {
			return false, err
		}
		// The command field may hold spaces and parentheses: the fields
		// after its last ")" are state, ppid, pgrp.
		text := string(data)
		fields := strings.Fields(text[strings.LastIndexByte(text, ')')+1:])
		if len(fields) >= 3 && fields[2] == want && fields[0] != "Z" && fields[0] != "X" {
			return true, nil
		}
	}
	return false, nil
}
