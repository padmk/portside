package shim

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/padmk/portside/internal/app"
)

// The Linux side's readings of /proc and of the cgroup tree, kept free of
// build tags so their tests run on every platform with injected readers.

const cgroupRoot = "/sys/fs/cgroup"

// procScanLimit bounds the entries of /proc one census reads.
const procScanLimit = 1 << 17

// procFS reads one machine's /proc and cgroup files; proc_linux.go holds
// this machine's.
type procFS struct {
	readFile func(name string) ([]byte, error)
	readDir  func(name string, n int) ([]string, error) // at most n names
	self     int                                        // the shim's pid
}

// members counts the live members of the run. In a scope (cg is its path)
// that is every process cgroup.procs lists but the shim, from that one
// read: a stat after it could miss a member forked meanwhile, and cgroup
// v2 lists no process whose threads have all ended. Otherwise it is the
// members of group pgid, by the double census.
func (fs procFS) members(pgid int, cg string) (int, error) {
	if cg == "" {
		return fs.groupMembers(pgid)
	}
	pids, err := fs.scopePids(cg)
	if err != nil {
		return -1, err
	}
	return len(pids), nil
}

// scopePids lists the scope's processes but the shim.
func (fs procFS) scopePids(cg string) ([]int, error) {
	data, err := fs.readFile(filepath.Join(cgroupRoot, cg, "cgroup.procs"))
	if err != nil {
		return nil, err
	}
	pids, err := parsePids(string(data))
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(pids, func(p int) bool { return p == fs.self }), nil
}

// procStat reads pid's state and the fields after it from /proc/<pid>/stat.
// The command field may hold spaces and parentheses, so the fields start
// after its last ")".
func (fs procFS) procStat(pid int) (string, []string, error) {
	data, err := fs.readFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return "", nil, err
	}
	text := string(data)
	fields := strings.Fields(text[strings.LastIndexByte(text, ')')+1:])
	if len(fields) < 20 {
		return "", nil, errors.New("short /proc stat")
	}
	return fields[0], fields, nil
}

// groupMembers is the double census of /proc (owner decision 9): one
// listing is not a snapshot, so the group is empty only when a second
// census, listed after the first ended, finds no member either. A group
// whose members fork and exit in step with both censuses still reads as
// empty: the documented limit of plain mode.
func (fs procFS) groupMembers(pgid int) (int, error) {
	for range 2 {
		pids, err := fs.groupCensus(pgid)
		if err != nil {
			return -1, err
		}
		if len(pids) > 0 {
			return len(pids), nil
		}
	}
	return 0, nil
}

// groupCensus lists group pgid's processes. Only the leader is judged by
// its state, as it stays unreaped until the shim retires: any other
// process that reads Z may be one whose main thread ended while its other
// threads run.
func (fs procFS) groupCensus(pgid int) ([]int, error) {
	names, err := fs.readDir("/proc", procScanLimit)
	if err != nil {
		return nil, err
	}
	if len(names) == procScanLimit {
		return nil, errors.New("too many processes to take a census of")
	}
	want := strconv.Itoa(pgid)
	var pids []int
	for _, name := range names {
		pid, err := strconv.Atoi(name)
		if err != nil {
			continue
		}
		state, fields, err := fs.procStat(pid)
		switch {
		case errors.Is(err, os.ErrNotExist), errors.Is(err, unix.ESRCH), errors.Is(err, os.ErrPermission):
			continue // gone since the listing, or another account's under hidepid
		case err != nil:
			return nil, err
		}
		if fields[2] == want && (pid != pgid || state != "Z" && state != "X") {
			pids = append(pids, pid)
		}
	}
	return pids, nil
}

// scopeUnit is the scope the daemon starts run id's shim in.
func scopeUnit(id string) string { return app.ID + "-shim-" + id + ".scope" }

// cgroupPath is the unified (v2) hierarchy's path in a /proc/<pid>/cgroup
// text: the line "0::<path>".
func cgroupPath(text string) (string, error) {
	for line := range strings.Lines(text) {
		if path, ok := strings.CutPrefix(strings.TrimSpace(line), "0::"); ok {
			return path, nil
		}
	}
	return "", errors.New("no unified cgroup hierarchy")
}

// inService reports whether any hierarchy of a /proc/<pid>/cgroup text,
// unified or not, places the process inside a systemd service.
func inService(text string) bool {
	for line := range strings.Lines(text) {
		parts := strings.SplitN(strings.TrimSpace(line), ":", 3)
		if len(parts) != 3 {
			continue
		}
		for part := range strings.SplitSeq(parts[2], "/") {
			if strings.HasSuffix(part, ".service") {
				return true
			}
		}
	}
	return false
}

// parsePids reads a cgroup.procs text.
func parsePids(text string) ([]int, error) {
	var pids []int
	for f := range strings.FieldsSeq(text) {
		pid, err := strconv.Atoi(f)
		if err != nil {
			return nil, err
		}
		pids = append(pids, pid)
	}
	return pids, nil
}
