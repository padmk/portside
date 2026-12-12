// Package shimclient is the daemon's side of shim runs on the machine: the
// run directory's facts (design section 2.2), the probes classify reads
// (section 6.2), the shim's launcher (sections 6.1 and 8) and the control
// connection (section 4). The decisions are internal/supervisor/runview's;
// this package carries out its effects and reads its inputs.
package shimclient

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/padmk/portside/internal/paths"
	"github.com/padmk/portside/internal/shim"
	"github.com/padmk/portside/internal/supervisor/runview"
)

// Files of a run directory the daemon writes or names (design section
// 2.2); the shim's own are named in internal/shim.
const (
	ReadyFile   = "ready"     // F2
	SettledFile = "settled"   // F4
	HintFile    = "shim.json" // the shim's pid and start stamp after the fork
	ShimLogFile = "shim.log"  // the shim's standard output and error
)

// Name prefixes in the shims directory: a run being staged (d1) and one
// being removed (T5).
const (
	stagePrefix = ".new-"
	trashPrefix = ".trash-"
)

// inventoryWorkers bounds the inventory's concurrent spec.json reads.
const inventoryWorkers = 8

// NewID is a new run id: 16 hex characters from crypto/rand.
func NewID() string {
	var b [8]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never fails
	return hex.EncodeToString(b[:])
}

// Staged is a run directory from d1 on: its lock is held through Lock
// until the shim inherits it.
type Staged struct {
	ID   string
	Dir  string // shims/.new-<id> until Publish, then shims/<id>
	Lock *os.File

	shims     string
	published bool
}

// Stage is d1: shims/.new-<id> with its lock taken and spec.json written
// durably. spec.ID names the run; its env keeps the last value of each
// name. A socket path over the platform's limit fails before anything is
// made. On failure what was made is removed.
func Stage(shims string, spec shim.Spec) (*Staged, error) {
	shims, err := filepath.Abs(shims) // the shim and the socket limit see the same path
	if err != nil {
		return nil, err
	}
	if err := paths.CheckSockPath(filepath.Join(shims, spec.ID, shim.SockFile)); err != nil {
		return nil, err
	}
	spec.Env = dedupEnv(spec.Env)
	data, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(shims, paths.DirMode); err != nil {
		return nil, err
	}
	st := &Staged{ID: spec.ID, Dir: filepath.Join(shims, stagePrefix+spec.ID), shims: shims}
	if err := os.Mkdir(st.Dir, paths.DirMode); err != nil {
		return nil, err
	}
	if err := st.stage(data); err != nil {
		st.Discard()
		return nil, err
	}
	return st, nil
}

func (st *Staged) stage(spec []byte) error {
	lock, err := os.OpenFile(filepath.Join(st.Dir, shim.LockFile), os.O_CREATE|os.O_EXCL|os.O_RDWR|unix.O_CLOEXEC, paths.FileMode)
	if err != nil {
		return err
	}
	st.Lock = lock
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return fmt.Errorf("lock %s: %w", lock.Name(), err)
	}
	return paths.WriteDurable(filepath.Join(st.Dir, shim.SpecFile), spec)
}

// dedupEnv keeps the last value of each name, as exec does, at the place
// of that value.
func dedupEnv(env []string) []string {
	last := make(map[string]int, len(env))
	for i, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		last[name] = i
	}
	out := make([]string, 0, len(last))
	for i, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if last[name] == i {
			out = append(out, kv)
		}
	}
	return out
}

// Publish is d2: the rename to shims/<id> and a sync of the shims
// directory (F0). On failure the staging directory is removed and the
// lock closed; an error means the run was not published. The caller
// checks admission before, under its lock.
func (st *Staged) Publish() error {
	dir := filepath.Join(st.shims, st.ID)
	if err := os.Rename(st.Dir, dir); err != nil {
		st.Discard()
		return err
	}
	st.Dir, st.published = dir, true
	// The run is visible from the rename on, so a failed sync is not a
	// failed publication: a reboot returns the directory to its staging
	// name, which the start-up sweep removes (design section 20, F15).
	_ = syncDir(st.shims)
	return nil
}

// Discard closes the lock and removes the directory unless it was
// published: a published run is classified and settled like any other.
func (st *Staged) Discard() {
	st.CloseLock()
	if !st.published {
		// Best effort: a staging directory left behind is swept at the
		// next daemon start.
		_ = os.RemoveAll(st.Dir)
	}
}

// CloseLock closes the daemon's copy of the lock: a published run that is
// never launched is then found never to have run.
func (st *Staged) CloseLock() {
	if st.Lock != nil {
		_ = st.Lock.Close() // a lock file only; closing it releases the flock
		st.Lock = nil
	}
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// Sweep is step 2 of the daemon's start (section 6.4): it removes every
// staging and trash directory and every run directory that holds F4. None
// can have a live shim. A missing shims directory is empty.
func Sweep(shims string) error {
	entries, err := os.ReadDir(shims)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, e := range entries {
		name := e.Name()
		switch {
		case strings.HasPrefix(name, stagePrefix), strings.HasPrefix(name, trashPrefix):
			errs = append(errs, os.RemoveAll(filepath.Join(shims, name)))
		case strings.HasPrefix(name, "."), !e.IsDir():
		default:
			if exists(filepath.Join(shims, name, SettledFile)) {
				Remove(shims, name)
			}
		}
	}
	return errors.Join(errs...)
}

// Remove is T5: Retire without an answer. Best effort and nothing waits
// for it: F4 is the release, and what is left is swept at the next start.
func Remove(shims, id string) { _ = Retire(shims, id) }

// Retire takes a run directory out of the inventory: it is renamed to
// shims/.trash-<id> and the shims directory synced, so the rename is
// durable when Retire returns. A directory already gone counts as retired.
// The trash is removed best effort; the next start sweeps what is left.
func Retire(shims, id string) error {
	trash := filepath.Join(shims, trashPrefix+id)
	renamed := os.Rename(filepath.Join(shims, id), trash)
	if renamed != nil && !errors.Is(renamed, fs.ErrNotExist) {
		return renamed
	}
	if err := syncDir(shims); err != nil {
		return err
	}
	if renamed == nil {
		_ = os.RemoveAll(trash)
	}
	return nil
}

// Entry is one visible run directory the inventory read (section 6.4,
// step 5). Err is set when its spec.json could not be read.
type Entry struct {
	ID   string
	Spec shim.Spec
	Err  error
}

// Found is the entry as the run view takes it.
func (e Entry) Found() runview.Found {
	return runview.Found{ID: e.ID, Server: e.Spec.Server, Port: e.Spec.Port, Record: e.Spec.Record, SpecOK: e.Err == nil}
}

// Inventory reads spec.json of every visible run directory, eight at a
// time: local file I/O only, sorted by id. A missing shims directory has
// none; an unreadable one is an error, and the caller admits no start.
func Inventory(shims string) ([]Entry, error) {
	dirents, err := os.ReadDir(shims)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Entry
	for _, e := range dirents {
		if !strings.HasPrefix(e.Name(), ".") && e.IsDir() {
			out = append(out, Entry{ID: e.Name()})
		}
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, inventoryWorkers)
	for i := range out {
		wg.Add(1)
		sem <- struct{}{}
		go func(e *Entry) {
			defer func() { <-sem; wg.Done() }()
			e.Spec, e.Err = ReadSpec(filepath.Join(shims, e.ID))
		}(&out[i])
	}
	wg.Wait()
	return out, nil
}

// ReadSpec reads a run directory's spec.json and checks that it names the
// directory's run.
func ReadSpec(dir string) (shim.Spec, error) {
	var spec shim.Spec
	if err := readJSON(filepath.Join(dir, shim.SpecFile), &spec); err != nil {
		return spec, err
	}
	if spec.ID != filepath.Base(dir) {
		return spec, fmt.Errorf("%s names run %q", filepath.Join(dir, shim.SpecFile), spec.ID)
	}
	return spec, nil
}

func readJSON(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// present reports whether path exists; an error other than its absence
// is returned.
func present(path string) (bool, error) {
	_, err := os.Lstat(path)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	}
	return false, err
}

// CreateReady creates F2 once; created reports whether this call made it
// (and so fires on_recover). An error with created means F2 exists but
// its directory's sync failed.
func CreateReady(dir string, at time.Time) (created bool, err error) {
	data, err := json.Marshal(struct {
		At time.Time `json:"at"`
	}{at})
	if err != nil {
		return false, err
	}
	return paths.WriteOnce(filepath.Join(dir, ReadyFile), data)
}

// CreateSettled creates F4 once (T3), with the meaning of CreateReady's
// results.
func CreateSettled(dir string) (created bool, err error) {
	return paths.WriteOnce(filepath.Join(dir, SettledFile), nil)
}

// writeHint writes shim.json, the shim's pid and start stamp, after the
// fork. It is a hint for the "End" action of a shim that never answered,
// so it is neither durable nor required.
func writeHint(dir string, p shim.Proc) error {
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return paths.WriteFile(filepath.Join(dir, HintFile), data)
}

// ReadHint reads shim.json.
func ReadHint(dir string) (shim.Proc, error) {
	var p shim.Proc
	err := readJSON(filepath.Join(dir, HintFile), &p)
	return p, err
}
