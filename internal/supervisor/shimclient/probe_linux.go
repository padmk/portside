package shimclient

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/padmk/portside/internal/procgroup"
	"github.com/padmk/portside/internal/shim"
	"github.com/padmk/portside/internal/supervisor/runview"
)

const cgroupRoot = "/sys/fs/cgroup"

// BootID is this boot's id from /proc.
func BootID() (string, error) {
	data, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return strings.TrimSpace(string(data)), err
}

// groupObs reads the membership of a dead shim's run (row C4): its
// scope's cgroup.events when child.json names one (the unit name holds the
// run id, so the path is never reused), else the plain rule.
func groupObs(child shim.Child) runview.GroupObs {
	if child.Cgroup == "" {
		return plainObs(child.PGID)
	}
	o := runview.GroupObs{Scope: true}
	data, err := os.ReadFile(filepath.Join(cgroupRoot, child.Cgroup, "cgroup.events"))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		o.CgroupGone = true
	case err != nil:
		o.Unread = true
	default:
		o.Populated, err = populated(string(data))
		o.Unread = err != nil
	}
	return o
}

// Survivors lists the live processes of a run whose shim is gone, for the
// "End" action of a Recorded{survivors} run: the scope's cgroup.procs, or
// the members of its group.
func Survivors(child shim.Child) ([]int, error) {
	if child.Cgroup == "" {
		return procgroup.Members(child.PGID)
	}
	data, err := os.ReadFile(filepath.Join(cgroupRoot, child.Cgroup, "cgroup.procs"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil // the scope is gone with its last process
	}
	if err != nil {
		return nil, err
	}
	return shim.ParsePids(string(data))
}
