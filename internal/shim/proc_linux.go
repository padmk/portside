package shim

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/padmk/portside/internal/shim/core"
)

// The Linux side follows the rules observed on Darwin (proc_darwin.go)
// with Linux's calls; it has not been observed on a real Linux kernel.

// fdDir lists the descriptors this process holds.
const fdDir = "/proc/self/fd"

// host is this machine's /proc and cgroup tree.
var host = procFS{readFile: os.ReadFile, readDir: readNames, self: os.Getpid()}

func readNames(name string, n int) ([]string, error) {
	dir, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	return dir.Readdirnames(n)
}

// waitLeader blocks until the child pid has ended and returns its exit,
// leaving it unreaped: waitid with WEXITED|WNOWAIT. For SIGCHLD, si_pid,
// si_uid and si_status follow si_signo, si_errno, si_code and the padding
// to the union.
func waitLeader(pid int) (core.Exit, error) {
	for {
		var info unix.Siginfo
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return core.Exit{}, err
		}
		child := (*[3]int32)(unsafe.Add(unsafe.Pointer(&info), uintptr(8)+unsafe.Sizeof(uintptr(0))))
		if info.Signo == int32(unix.SIGCHLD) && child[0] == int32(pid) {
			return decode(info.Code, child[2]), nil
		}
	}
}

// members counts the live members of the run (procFS.members).
func members(pgid int, cg string) (int, error) { return host.members(pgid, cg) }

// groupPids lists the live members of group pgid from one census.
func groupPids(pgid int) ([]int, error) { return host.groupCensus(pgid) }

// procStart is pid's start in clock ticks after boot, with the boot id.
func procStart(pid int) (string, error) {
	start, _, err := procState(pid)
	return start, err
}

// procState is pid's start stamp and whether it has exited unreaped (a
// zombie). A pid no process has fails with ENOENT.
func procState(pid int) (start string, zombie bool, err error) {
	state, fields, err := host.procStat(pid)
	if err != nil {
		return "", false, err
	}
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", false, err
	}
	return strings.TrimSpace(string(boot)) + ":" + fields[19], state == "Z" || state == "X", nil
}

// placement checks where the shim runs (design section 8.2) and returns
// its scope's cgroup path: in a scope, the cgroup is the run's scope and
// holds the shim alone; plain, the shim is in no systemd service.
func placement(spec Spec) (string, error) {
	data, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return "", err
	}
	switch spec.Launcher {
	case LaunchScope:
		path, err := cgroupPath(string(data))
		if err != nil {
			return "", err
		}
		if filepath.Base(path) != scopeUnit(spec.ID) {
			return "", errors.New("cgroup " + path + " is not the run's scope")
		}
		others, err := host.scopePids(path)
		if err != nil {
			return "", err
		}
		if len(others) > 0 {
			return "", errors.New("the scope " + path + " holds other processes")
		}
		return path, nil
	case LaunchPlain:
		if inService(string(data)) {
			return "", errors.New("the shim is inside a systemd service")
		}
		return "", nil
	}
	return "", errors.New("unknown launcher " + strconv.Quote(spec.Launcher))
}

// killScope sends SIGKILL to every process of the scope but the shim,
// each through a pidfd taken before checking that the pid is still listed,
// so a reused pid is never signalled. A process no pidfd can be had for
// (an old kernel, a seccomp filter, no descriptor left) is left alone: the
// census after the sweep reports it as a survivor.
func killScope(cg string) {
	pids, err := host.scopePids(cg)
	if err != nil {
		return // the census after the sweep cannot tell either and retries
	}
	for _, pid := range pids {
		fd, err := unix.PidfdOpen(pid, 0)
		if err != nil {
			continue // gone already, or unverifiable: the census reports what stays
		}
		if listed, lerr := host.scopePids(cg); lerr == nil && slices.Contains(listed, pid) {
			_ = unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0) // a member that ended meanwhile needs none
		}
		_ = unix.Close(fd)
	}
}

// sockPeerUID is the user id of the process at the other end of the unix
// socket fd (SO_PEERCRED).
func sockPeerUID(fd int) (int, error) {
	cred, err := unix.GetsockoptUcred(fd, unix.SOL_SOCKET, unix.SO_PEERCRED)
	if err != nil {
		return -1, err
	}
	return int(cred.Uid), nil
}
