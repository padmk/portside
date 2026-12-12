package shimclient

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/padmk/portside/internal/procgroup"
	"github.com/padmk/portside/internal/shim"
	"github.com/padmk/portside/internal/supervisor/runview"
)

// Facts are the files a probe read. Child and End are read only with the
// lock free, when their writer is dead and they are final.
type Facts struct {
	Spec  shim.Spec
	Child *shim.Child // F1
	End   *shim.End   // F3
}

// Probe reads what classify needs of the run directory dir (design
// section 6.2), but the session: the lock test first, then the files,
// then, for a dead shim whose run has F1 and no F3 in this boot, the
// membership of its group. bootNow is this boot's id, "" when it could
// not be read. A file that exists and cannot be read or parsed clears
// FilesOK, so it never reads as absent. A settled run needs no more.
func Probe(dir, bootNow string) (runview.Inputs, Facts) {
	var f Facts
	in := runview.Inputs{Lock: TestLock(filepath.Join(dir, shim.LockFile))}
	if in.Lock == runview.LockUnknown {
		return in, f
	}
	spec, err := ReadSpec(dir)
	f.Spec = spec
	ready, rerr := present(filepath.Join(dir, ReadyFile))
	settled, serr := present(filepath.Join(dir, SettledFile))
	in.FilesOK = errors.Join(err, rerr, serr) == nil
	in.Ready, in.Settled = ready, settled
	if !in.FilesOK || in.Lock == runview.LockHeld || in.Settled {
		return in, f
	}
	in.BootSpec, in.BootNow = spec.Boot, bootNow
	var child shim.Child
	in.Child, err = readFact(filepath.Join(dir, shim.ChildFile), &child)
	if err != nil {
		in.FilesOK = false
		return in, f
	}
	if in.Child {
		f.Child = &child
	}
	var end shim.End
	in.End, err = readFact(filepath.Join(dir, shim.EndFile), &end)
	if err == nil && in.End {
		f.End = &end
		in.EndStopped, in.EndUptimeMs, in.EndAt = end.Stopped, end.UptimeMs, end.At.UnixNano()
		in.EndCode, err = exitCode(end.Code, end.Signal)
	}
	if err != nil {
		in.FilesOK = false
		return in, f
	}
	if in.Child && !in.End && in.BootSpec != "" && in.BootSpec == in.BootNow {
		in.Members = runview.Members(child.Start, groupObs(child))
	}
	return in, f
}

// readFact reads the JSON fact at path into v; ok is false when it does
// not exist.
func readFact(path string, v any) (ok bool, err error) {
	err = readJSON(path, v)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	}
	return false, err
}

// TestLock is the lock test: a second open of the lock file and a shared
// lock that cannot block, released at once. A lock that cannot be opened
// or tested is LockUnknown.
func TestLock(path string) runview.Lock {
	f, err := os.Open(path)
	if err != nil {
		return runview.LockUnknown
	}
	defer f.Close()
	switch err := unix.Flock(int(f.Fd()), unix.LOCK_SH|unix.LOCK_NB); {
	case err == nil:
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN) // the close releases it too
		return runview.LockFree
	case errors.Is(err, unix.EWOULDBLOCK):
		return runview.LockHeld
	}
	return runview.LockUnknown
}

// plainObs reads a group without a scope (row C4): the process at the
// group id, zombies ignored, and when it is absent a census of the group.
func plainObs(pgid int) runview.GroupObs {
	start, zombie, err := shim.ProcState(pgid)
	switch {
	case err == nil && !zombie:
		return runview.GroupObs{Leader: runview.ProcObs{Present: true, Start: start}}
	case err != nil && !gone(err):
		return runview.GroupObs{Census: -1}
	}
	pids, err := procgroup.Members(pgid)
	if err != nil {
		return runview.GroupObs{Census: -1}
	}
	return runview.GroupObs{Census: len(pids)}
}

// gone reports an error that says the process does not exist.
func gone(err error) bool {
	return errors.Is(err, unix.ESRCH) || errors.Is(err, fs.ErrNotExist)
}

// exitCode is the code end.json or a status records: the code itself, or
// 128 plus the number of the signal that ended the leader.
func exitCode(code *int, signal string) (int, error) {
	if code != nil {
		return *code, nil
	}
	n := int(unix.SignalNum(signal))
	if n == 0 { // a signal without a name, written as SIG and its number
		n, _ = strconv.Atoi(strings.TrimPrefix(signal, "SIG"))
	}
	if n <= 0 {
		return 0, fmt.Errorf("an exit with neither a code nor a known signal (%q)", signal)
	}
	return 128 + n, nil
}

// populated reads the populated flag of a cgroup.events text.
func populated(text string) (bool, error) {
	for line := range strings.Lines(text) {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "populated "); ok {
			switch v {
			case "0":
				return false, nil
			case "1":
				return true, nil
			}
		}
	}
	return false, errors.New("cgroup.events has no populated flag")
}

// LivePids lists the live processes of the run in dir: its group (or
// scope) as child.json names it, and its shim when shim.json's process
// still runs.
func LivePids(dir string) []int {
	var pids []int
	var child shim.Child
	if readJSON(filepath.Join(dir, shim.ChildFile), &child) == nil {
		pids, _ = Survivors(child) // an unread group lists none
	}
	if p, err := ReadHint(dir); err == nil {
		if start, zombie, err := shim.ProcState(p.PID); err == nil && !zombie && start == p.Start {
			pids = append(pids, p.PID)
		}
	}
	return pids
}
