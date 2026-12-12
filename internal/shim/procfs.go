package shim

import (
	"errors"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/padmk/portside/internal/app"
	"github.com/padmk/portside/internal/procgroup"
)

// The Linux side's readings of /proc and of the cgroup tree, kept free of
// build tags so their tests run on every platform with injected readers.

const cgroupRoot = "/sys/fs/cgroup"

// procFS reads one machine's /proc and cgroup files; proc_linux.go holds
// this machine's. The group census and the stat reads are procgroup's.
type procFS struct {
	procgroup.ProcFS
	self int // the shim's pid
}

// members counts the live members of the run. In a scope (cg is its path)
// that is every process cgroup.procs lists but the shim, from that one
// read: a stat after it could miss a member forked meanwhile, and cgroup
// v2 lists no process whose threads have all ended. Otherwise it is the
// members of group pgid, by procgroup's double census.
func (fs procFS) members(pgid int, cg string) (int, error) {
	if cg == "" {
		pids, err := fs.Members(pgid)
		if err != nil {
			return -1, err
		}
		return len(pids), nil
	}
	pids, err := fs.scopePids(cg)
	if err != nil {
		return -1, err
	}
	return len(pids), nil
}

// scopePids lists the scope's processes but the shim.
func (fs procFS) scopePids(cg string) ([]int, error) {
	data, err := fs.ReadFile(filepath.Join(cgroupRoot, cg, "cgroup.procs"))
	if err != nil {
		return nil, err
	}
	pids, err := parsePids(string(data))
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(pids, func(p int) bool { return p == fs.self }), nil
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
