package shim

import "net"

// The shim's readings of processes, exported for the daemon's side of a
// run (internal/supervisor/shimclient), so both compare the same stamps
// and count members by the same rules.

// ProcState is pid's native start stamp, as child.json records it, and
// whether pid has exited unreaped (a zombie). A pid no process has fails
// with ESRCH on Darwin and ENOENT on Linux.
func ProcState(pid int) (start string, zombie bool, err error) { return procState(pid) }

// GroupMembers counts the live members of process group pgid, zombies
// left out: on Linux by the double census of /proc.
func GroupMembers(pgid int) (int, error) { return members(pgid, "") }

// GroupPids lists the live members of process group pgid.
func GroupPids(pgid int) ([]int, error) { return groupPids(pgid) }

// PeerUID is the user id of the process at the other end of c.
func PeerUID(c *net.UnixConn) (int, error) { return peerUID(c) }

// ScopeUnit is the systemd scope a run's shim runs in on Linux.
func ScopeUnit(id string) string { return scopeUnit(id) }

// CgroupPath is the unified (v2) hierarchy's path in a /proc/<pid>/cgroup
// text.
func CgroupPath(text string) (string, error) { return cgroupPath(text) }

// InService reports whether a /proc/<pid>/cgroup text places the process
// inside a systemd service.
func InService(text string) bool { return inService(text) }

// ParsePids reads a cgroup.procs text.
func ParsePids(text string) ([]int, error) { return parsePids(text) }
