package supervisor

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/paths"
	"github.com/padmk/portside/internal/supervisor/loop"
)

// stateFormat is the format of state.json this daemon writes and reads. A
// file of any other format is treated as unreadable: there is no decoder
// for older ones.
const stateFormat = 3

// persisted is state.json. It holds the loop's image and nothing else: the
// executor writes stateOf(image), and load reads it back as the image.
type persisted struct {
	Format int `json:"format"`
	// Running are the records the user wants running, by record id;
	// NextRecord is the record number the next id follows.
	Running    []loop.RecordID `json:"running"`
	NextRecord uint64          `json:"nextRecord,omitempty"`
	// Servers is each record's entry, keyed by its id.
	Servers map[loop.RecordID]exitState `json:"servers,omitempty"`
	// Applied are the runs whose exits this history holds; Boot the boot
	// the copies were saved under.
	Applied []string `json:"applied,omitempty"`
	Boot    string   `json:"boot,omitempty"`
	// Temporary are the temporary copies with their intent and definitions.
	Temporary []temporaryState `json:"temporary,omitempty"`
	// Saved is when the file was written.
	Saved time.Time `json:"saved,omitzero"`
}

// exitState is one record's entry.
type exitState struct {
	Name    string        `json:"name"`
	Status  Status        `json:"status"`
	Note    string        `json:"note,omitempty"`
	Exit    loop.ExitFact `json:"exit"`
	Retries int           `json:"retries,omitempty"`
	Crashes int           `json:"crashes,omitempty"`
	Restart bool          `json:"restartPending,omitempty"`
	Done    bool          `json:"done,omitempty"`
	// The trigger of the round the hooks report on, what hooks reported and
	// the schedule.
	Trigger  string             `json:"trigger,omitempty"`
	Hooks    loop.HookState     `json:"hooks"`
	Schedule loop.ScheduleState `json:"schedule"`
	// When the latest run ended and the latest success did, Unix nanoseconds.
	SettledAt int64 `json:"settledAt,omitempty"`
	DoneAt    int64 `json:"doneAt,omitempty"`
}

// temporaryState is a temporary copy: its record, its own intent and the
// definition the shell admitted it with (see temporary).
type temporaryState struct {
	ID         loop.RecordID   `json:"id"`
	Wanted     bool            `json:"wanted,omitempty"`
	Dismissed  bool            `json:"dismissed,omitempty"`
	Definition json.RawMessage `json:"definition"`
}

func statePath(stateDir string) string { return filepath.Join(stateDir, "state.json") }

// unreadablePath is where an unreadable state.json is kept.
func unreadablePath(state string) string { return state + ".unreadable" }

// save is the executor's write of the loop's image, the only write of
// state.json. The loop keeps one save in flight.
func (s *Supervisor) save(x loop.Save) error {
	if s.keepFailed {
		s.saved(errStateKept)
		return errStateKept
	}
	st := stateOf(x.Image)
	st.Saved = time.Now()
	err := writeState(s.state, st)
	s.saved(err)
	return err
}

// errStateKept is the error of a save while an unreadable state file could
// not be kept: the file stays as it is.
var errStateKept = errors.New("the unreadable state file could not be kept, so it is not replaced")

// stateOf is the file layout of the loop's image.
func stateOf(img loop.Image) persisted {
	st := persisted{Format: stateFormat, Running: slices.Clone(img.Wanted), NextRecord: img.NextRecord,
		Servers: map[loop.RecordID]exitState{}, Applied: slices.Clone(img.Applied),
		Boot: img.Boot}
	for _, e := range img.Servers {
		st.Servers[e.ID] = exitState{Name: e.Name, Status: Status(e.Status), Note: e.Note, Retries: e.Retries, Crashes: e.Crashes,
			Restart: e.RestartPending, Done: e.Done, Exit: e.LastExit, Hooks: e.Hooks, Schedule: e.Schedule,
			Trigger: triggerName(e.Trigger), SettledAt: e.SettledAt, DoneAt: e.DoneAt}
	}
	for _, c := range img.Copies {
		st.Temporary = append(st.Temporary, temporaryState{ID: c.ID, Wanted: c.Wanted, Dismissed: c.Dismissed, Definition: json.RawMessage(c.Opaque)})
	}
	return st
}

// imageOf is the loop's image of a state file read by readStateFile.
func imageOf(st persisted, cfg *config.Config) loop.Image {
	img := loop.Image{Wanted: slices.Clone(st.Running), Applied: slices.Clone(st.Applied),
		Boot: st.Boot, NextRecord: st.NextRecord}
	for _, id := range slices.Sorted(maps.Keys(st.Servers)) {
		e := st.Servers[id]
		img.Servers = append(img.Servers, loop.ImageServer{
			ID: id, Name: e.Name, Status: loop.Status(e.Status), Note: e.Note, Retries: e.Retries, Crashes: e.Crashes,
			RestartPending: e.Restart, Done: e.Done, LastExit: e.Exit, Hooks: e.Hooks, Schedule: e.Schedule,
			SettledAt: e.SettledAt, DoneAt: e.DoneAt, Trigger: triggerNamed(e.Trigger),
		})
	}
	for _, c := range st.Temporary {
		// readStateFile decoded every definition before it returned st.
		t, _ := decodeTemporary(string(c.Definition))
		img.Copies = append(img.Copies, loop.ImageCopy{ID: c.ID, Origin: t.Origin, Def: loopDef(cfg, t.Config), Opaque: string(c.Definition),
			Wanted: c.Wanted, Dismissed: c.Dismissed})
	}
	return img
}

// saved records whether a state write worked, logging when that
// changes: without the file, a server the user stopped starts again after
// a daemon crash.
func (s *Supervisor) saved(err error) {
	msg := ""
	if err != nil {
		// The temporary file's name changes with every write.
		if pe, ok := errors.AsType[*fs.PathError](err); ok {
			err = pe.Err
		}
		msg = fmt.Sprintf("%s: %v", paths.ShortenHome(filepath.Dir(s.state)), err)
	}
	s.mu.Lock()
	prev := s.saveErr
	s.saveErr = msg
	s.mu.Unlock()
	if msg == prev {
		return
	}
	switch {
	case msg != "" && prev == "":
		log.Printf("state: cannot save to %s; servers stopped since may start again after a crash", msg)
	case msg == "":
		log.Print("state: saved again")
	}
	s.changes.Notify()
}

// SaveError reports why the server state could not be saved, or "" when the
// last write worked.
func (s *Supervisor) SaveError() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveErr
}

func writeState(path string, st persisted) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), paths.DirMode); err != nil {
		return err
	}
	return paths.WriteDurable(path, data)
}

// readStateFile reads the state file at path. A missing file is an empty state
// and no error. A file that cannot be read or parsed, or is of another
// format, is an empty state and an error; data is what could be read of it.
func readStateFile(path string) (st persisted, data []byte, err error) {
	data, err = os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return persisted{}, nil, nil
	case err != nil:
		return persisted{}, nil, err
	}
	if err := json.Unmarshal(data, &st); err != nil {
		return persisted{}, data, err
	}
	if st.Format != stateFormat {
		return persisted{}, data, fmt.Errorf("format %d, not %d", st.Format, stateFormat)
	}
	for _, id := range st.Running {
		if _, ok := st.Servers[id]; !ok {
			// The intent of a record with no history cannot be attached to it.
			return persisted{}, data, fmt.Errorf("the record %s is wanted but has no entry", id)
		}
	}
	for i, c := range st.Temporary {
		if _, err := decodeTemporary(string(c.Definition)); err != nil {
			return persisted{}, data, fmt.Errorf("the definition of the copy %s: %w", c.ID, err)
		}
		// The file is indented; a definition is compared as the loop holds it, compact.
		var compact bytes.Buffer
		if err := json.Compact(&compact, c.Definition); err != nil {
			return persisted{}, data, fmt.Errorf("the definition of the copy %s: %w", c.ID, err)
		}
		st.Temporary[i].Definition = compact.Bytes()
	}
	return st, data, nil
}

// load reads the previous daemon's state and returns the loop's image. An
// unreadable file loses intent and history, not ownership (the runs the
// inventory found show as removed servers' runs): it is kept as state.json.unreadable and
// reported, and the daemon starts from an empty state. When that copy
// cannot be kept, state.json is not replaced during this daemon's life:
// every save fails with the reason, so a stop reports that its intent could
// not be saved.
func (s *Supervisor) load(cfg *config.Config) *loop.Image {
	st, data, err := readStateFile(s.state)
	s.hasImage = err == nil && data != nil
	switch {
	case err == nil && data == nil:
		log.Printf("state: no state file at %s", paths.ShortenHome(s.state))
	case err != nil:
		s.unreadable = fmt.Sprintf("%s: %v", paths.ShortenHome(s.state), err)
		kept := false
		if data != nil {
			if werr := paths.WriteDurable(unreadablePath(s.state), data); werr != nil {
				s.unreadable += fmt.Sprintf("; could not keep a copy: %v", werr)
			} else {
				kept = true
				s.unreadable += "; kept as " + paths.ShortenHome(unreadablePath(s.state))
			}
		}
		if !kept {
			s.keepFailed = true
			s.unreadable += "; state.json is not replaced during this daemon's life"
		}
		log.Printf("state: cannot read %s; servers wanted before are not restored", s.unreadable)
	}
	img := imageOf(st, cfg)
	return &img
}

// recordIDLocked is the id of the record name resolves to in the last
// snapshot, "" for none.
func (s *Supervisor) recordIDLocked(name string) loop.RecordID {
	v, _ := s.snapViewLocked(name)
	return v.ID
}

// snapViewLocked is the view of the record name resolves to in the last
// snapshot, false before the first one.
func (s *Supervisor) snapViewLocked(name string) (loop.View, bool) {
	if s.snap == nil {
		return loop.View{}, false
	}
	return s.snap.view(name)
}

// UnreadableState reports why the previous daemon's state could not be
// read, or "" when it was read or there was none.
func (s *Supervisor) UnreadableState() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.unreadable
}
