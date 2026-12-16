// Package stopmark owns the stop marker (paths.StopMarker): the kind of the
// last deliberate daemon stop, until something starts a daemon explicitly.
// A daemon the service manager starts while a marker exists exits at once
// (design 6.4, step 3).
package stopmark

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/padmk/portside/internal/app"
	"github.com/padmk/portside/internal/paths"
)

// Kind is what the marker records.
type Kind int

const (
	// None: no deliberate stop is in effect.
	None Kind = iota
	// Detach: `daemon stop`; the servers kept running.
	Detach
	// All: `daemon stop --all`; every server is stopped too.
	All
)

func (k Kind) String() string {
	switch k {
	case None:
		return "none"
	case Detach:
		return "detach"
	case All:
		return "all"
	}
	return "unknown"
}

// ErrStopAllUnderWay refuses an explicit start while a stop of everything
// holds daemon.lock: the start would undo the stop it is part of.
var ErrStopAllUnderWay = fmt.Errorf("a stop of every server (`%s daemon stop --all`) is under way; start the daemon again once it has ended", app.ID)

// Read reads the marker. A marker that exists but cannot be read, or
// holds anything but `all`, counts as a detach, so no daemon serves past
// it. Writes replace the file whole, so a read needs no lock.
func Read() Kind {
	data, err := os.ReadFile(paths.StopMarker())
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return None
	case err == nil && strings.TrimSpace(string(data)) == All.String():
		return All
	}
	return Detach
}

// Stopped reports whether a deliberate stop is in effect.
func Stopped() bool { return Read() != None }

// CheckRestart refuses to undo a stop requested after a restart began.
func CheckRestart() error {
	if Stopped() {
		return fmt.Errorf("a stop was requested during the restart, so the daemon stays stopped; `%s daemon start` starts it", app.ID)
	}
	return nil
}

// MarkDetach records a deliberate stop that leaves the servers running.
// It writes the marker only when there is none, so it never replaces an
// `all` (design 6.5).
func MarkDetach() error {
	if err := stateDir(); err != nil {
		return err
	}
	_, err := paths.WriteOnce(paths.StopMarker(), []byte(Detach.String()+"\n"))
	return err
}

// MarkAll records a deliberate stop of the daemon and every server. It
// replaces a `detach`. The marker is durable when it returns.
func MarkAll() error {
	if err := stateDir(); err != nil {
		return err
	}
	return paths.WriteDurable(paths.StopMarker(), []byte(All.String()+"\n"))
}

// stateDir creates the state directory for a marker: a stop or an
// uninstall before any daemon ran still records itself.
func stateDir() error {
	return os.MkdirAll(filepath.Dir(paths.StopMarker()), paths.DirMode)
}

// ClearDetach removes a `detach` marker: a stop that failed withdraws it.
// An `all` stays.
func ClearDetach() error {
	data, err := os.ReadFile(paths.StopMarker())
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if f := strings.Fields(string(data)); len(f) == 0 || f[0] != Detach.String() {
		return nil
	}
	return remove()
}

// ClearForStart removes the marker for an explicit start (`daemon start`,
// `daemon restart`, or a command that starts the daemon it needs). It
// refuses with ErrStopAllUnderWay while the marker says `all` and another
// process holds daemon.lock: a stop of everything is under way.
func ClearForStart() error {
	if Read() == All && paths.LockHeld(filepath.Join(paths.StateDir(), paths.LockName)) {
		return ErrStopAllUnderWay
	}
	return remove()
}

// remove removes the marker durably; one that is gone is removed.
func remove() error {
	if err := os.Remove(paths.StopMarker()); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	return paths.SyncDir(filepath.Dir(paths.StopMarker()))
}
