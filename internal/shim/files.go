package shim

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/padmk/portside/internal/shim/core"
	"github.com/padmk/portside/internal/shim/seglog"
)

// Files of a run directory (design section 2.2).
const (
	LockFile  = "lock"
	SpecFile  = "spec.json"
	ChildFile = "child.json"
	EndFile   = "end.json"
	SockFile  = "sock"
)

// Launchers (design section 8.2).
const (
	LaunchScope = "scope"
	LaunchPlain = "plain"
)

// Spec is spec.json, the daemon's description of the run. Meta is the
// daemon's own and not read here.
type Spec struct {
	Proto    int             `json:"proto"`
	ID       string          `json:"id"`
	Record   string          `json:"record,omitempty"`
	Server   string          `json:"server"`
	Port     int             `json:"port"`
	Boot     string          `json:"boot"`
	Launcher string          `json:"launcher"`
	Argv     []string        `json:"argv"`
	Env      []string        `json:"env"`
	Dir      string          `json:"dir"`
	Cols     uint16          `json:"cols"`
	Rows     uint16          `json:"rows"`
	LogDir   string          `json:"logDir"`
	LogLimit int64           `json:"logLimit"`
	Banner   string          `json:"banner"`
	Meta     json.RawMessage `json:"meta,omitempty"`
}

// Proc names a process by pid and native start stamp.
type Proc struct {
	PID   int    `json:"pid"`
	Start string `json:"start"`
}

// Child is child.json (F1): written before the gate opens.
type Child struct {
	PID      int        `json:"pid"`
	Start    string     `json:"start"`
	PGID     int        `json:"pgid"`
	At       time.Time  `json:"at"`
	Shim     Proc       `json:"shim"`
	LogStart seglog.Pos `json:"logStart"`
	Cgroup   string     `json:"cgroup,omitempty"`
}

// End is end.json (F3): written once the group is empty and the log is
// closed. Code is absent when a signal ended the leader. Stopped records
// that a signal request was executed.
type End struct {
	Code     *int       `json:"code,omitempty"`
	Signal   string     `json:"signal,omitempty"`
	At       time.Time  `json:"at"`
	UptimeMs int64      `json:"uptimeMs"`
	LogEnd   seglog.Pos `json:"logEnd"`
	Lost     int64      `json:"lost"`
	Stopped  bool       `json:"stopped"`
}

// writeOnce writes v as name in dir only if name does not exist yet: a
// temporary file and a hard link to the name, which fails when it exists.
func writeOnce(dir, name string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "."+name+".*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp) //nolint:errcheck // the temporary name; the fact is the link
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Link(tmp, filepath.Join(dir, name))
}

// repeated is the first name env sets twice. The gate's environment keeps
// only the first, which s2 could not predict otherwise.
func repeated(env []string) string {
	seen := make(map[string]bool, len(env))
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if seen[name] {
			return name
		}
		seen[name] = true
	}
	return ""
}

// checkLock is step s1: lock is the inode of <dir>/lock, a second open of
// that path cannot take the lock, and lock itself can, so the lock is held
// through lock (taking a lock its own open file holds changes nothing).
func checkLock(lock *os.File, dir string) error {
	if lock == nil {
		return errors.New("no lock descriptor")
	}
	var held, named unix.Stat_t
	if err := unix.Fstat(int(lock.Fd()), &held); err != nil {
		return fmt.Errorf("the lock descriptor: %w", err)
	}
	path := filepath.Join(dir, LockFile)
	if err := unix.Stat(path, &named); err != nil {
		return err
	}
	if held.Dev != named.Dev || held.Ino != named.Ino {
		return errors.New("descriptor 0 is not " + path)
	}
	other, err := os.Open(path)
	if err != nil {
		return err
	}
	defer other.Close()
	switch err := unix.Flock(int(other.Fd()), unix.LOCK_EX|unix.LOCK_NB); {
	case err == nil:
		return errors.New(path + " is not locked")
	case !errors.Is(err, unix.EWOULDBLOCK):
		return err
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return fmt.Errorf("descriptor 0 does not hold the lock: %w", err)
	}
	return nil
}

// readSpec is step s2 but for the placement check. A level mismatch is
// reported as core.SpecLevel, every other failure as core.SpecOther.
func readSpec(dir string) (Spec, core.SpecErr, error) {
	var spec Spec
	data, err := os.ReadFile(filepath.Join(dir, SpecFile))
	if err != nil {
		return spec, core.SpecOther, err
	}
	if err := json.Unmarshal(data, &spec); err != nil {
		return spec, core.SpecOther, err
	}
	if spec.Proto != core.Proto {
		return spec, core.SpecLevel, fmt.Errorf("spec level %d, this shim's is %d", spec.Proto, core.Proto)
	}
	switch {
	case spec.ID != filepath.Base(dir):
		err = fmt.Errorf("spec id %q is not the directory's", spec.ID)
	case len(spec.Argv) == 0:
		err = errors.New("the spec has no command")
	case spec.LogLimit <= 0 || spec.Server == "":
		err = errors.New("the spec has no log name or limit")
	case repeated(spec.Env) != "":
		err = fmt.Errorf("the spec's env sets %s twice", repeated(spec.Env))
	}
	if err != nil {
		return spec, core.SpecOther, err
	}
	if st, err := os.Stat(spec.Dir); err != nil {
		return spec, core.SpecOther, fmt.Errorf("working directory: %w", err)
	} else if !st.IsDir() {
		return spec, core.SpecOther, fmt.Errorf("working directory %q is not a directory", spec.Dir)
	}
	if err := unix.Access(spec.LogDir, unix.W_OK); err != nil {
		return spec, core.SpecOther, fmt.Errorf("log directory %q: %w", spec.LogDir, err)
	}
	if _, err := lookPath(spec.Argv[0], pathOf(spec.Env), spec.Dir); err != nil {
		return spec, core.SpecOther, err
	}
	return spec, core.SpecOK, nil
}
