package supervisor

import (
	"encoding/json"
	"maps"
	"slices"
	"time"

	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/logbuf"
	"github.com/padmk/portside/internal/ports"
	"github.com/padmk/portside/internal/shellenv"
	"github.com/padmk/portside/internal/shim/seglog"
	"github.com/padmk/portside/internal/supervisor/host"
	"github.com/padmk/portside/internal/supervisor/loop"
)

const (
	defaultCols = 160
	defaultRows = 48
)

// rec is what the shell keeps about one server the loop knows by name: a
// configured server or a temporary copy of one. A dropped record still
// ending its run is shown from that run's definition (runMeta).
type rec struct {
	name string
	// record is the id of the record the latest published view named for
	// name; an exit of another record is not written to this one.
	record loop.RecordID
	// cfg is the definition: the configured one or a copy's frozen one.
	cfg  config.Server
	temp *temporary
	logs *logbuf.LogBuffer
	cols uint16
	rows uint16

	runDiagnostics
	// watch is what the scans of the watch patterns found (see watch.go);
	// nil without patterns. starts counts the start requests posted for
	// the server, which a queued watch restart compares.
	watch  *watchState
	starts int

	// restartAt is when a due automatic restart starts, for its note;
	// restartRetries the round's count it was computed for.
	restartAt      time.Time
	restartRetries int
}

// runDiagnostics holds the samples and readiness timestamp for the
// record's most recently bound run. A new run starts with no samples.
type runDiagnostics struct {
	boundRun loop.RunID
	readyAt  time.Time
	// detected is the tool a restart would use, sampled against this run.
	detected     *string
	listenPorts  []int
	listenHost   string
	missingSince time.Time
	listening    bool
	exposure     ports.Exposure  // where the live listeners can be reached from; "" until read
	kind         string          // the tool the live command starts (discover.CommandKind)
	external     *ports.Listener // foreign holder found while staging or while down
	cpu          float64
	mem          int64
	hist         history
}

// runMeta is the shell's part of a run's spec: the definition and the
// launch it was started with, so a later daemon shows and compares the
// run it finds as this one does.
type runMeta struct {
	Def    config.Server `json:"def"`
	Shell  string        `json:"shell"`
	Tool   string        `json:"tool,omitempty"`
	Inputs *launchInputs `json:"inputs,omitempty"`
}

// runWatch is the shell's handle on a live run: the watcher that follows
// its child and the time the child started (child.json), which the watcher
// reads. It is not durable; the run's meta is in the loop's snapshot.
type runWatch struct {
	started time.Time
	// stop ends the run's watcher.
	stop func()
}

func decodeMeta(raw json.RawMessage) *runMeta {
	if len(raw) == 0 {
		return nil
	}
	var m runMeta
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	return &m
}

// addRecLocked creates the shell's record of sv. With found the log
// buffer starts empty: the display of the run the inventory found seeds
// it.
func (s *Supervisor) addRecLocked(sv config.Server, temp *temporary, found bool) *rec {
	r := &rec{name: sv.Name, cfg: sv, temp: temp, cols: defaultCols, rows: defaultRows}
	lb := s.logBufs[sv.Name]
	if lb == nil {
		lb = logbuf.New(s.logDir, sv.Name, !found)
		s.logBufs[sv.Name] = lb
	}
	r.logs = lb
	s.recs[sv.Name] = r
	return r
}

// bindLocked is the shell's record for a live view the loop published. A
// record the shell made before the loop named it (at startup) is bound to
// the view's id in place; a record of another id is replaced by a new one.
// It is nil when the view has no definition the shell can read.
func (s *Supervisor) bindLocked(v loop.View, applied *config.Config) *rec {
	r := s.recs[v.Name]
	switch {
	case r == nil:
		return s.recordLocked(v, applied)
	case r.record == "":
		r.record = v.ID
		return r
	case r.record == v.ID:
		return r
	default:
		return s.recordLocked(v, applied)
	}
}

// recordLocked creates the shell's record of a live view the loop
// published: a copy from its frozen definition, a configured server from
// the applied configuration. It returns nil when the view has neither. Its
// log buffer is opened without reading a file.
func (s *Supervisor) recordLocked(v loop.View, applied *config.Config) *rec {
	r := &rec{name: v.Name, record: v.ID, cols: defaultCols, rows: defaultRows}
	if v.Origin != "" {
		t, err := decodeTemporary(v.Definition)
		if err != nil {
			return nil
		}
		r.temp, r.cfg = t, t.Config
	} else {
		sv, ok := applied.Server(v.Name)
		if !ok {
			return nil
		}
		r.cfg = sv
	}
	r.logs = s.logBufLocked(v.Name)
	s.recs[v.Name] = r
	return r
}

// took takes in a snapshot the host published (on the host goroutine, or
// in New): it stamps the times the views changed, keeps the shell's
// records and run watchers in step with the loop's, and tells
// subscribers.
func (s *Supervisor) took(snap *host.Snapshot) {
	s.mu.Lock()
	if s.snap != nil && snap != s.snap {
		select {
		case <-s.snap.Changed():
		default:
			// An older snapshot than the one taken in: keep the newer.
			s.mu.Unlock()
			return
		}
	}
	s.snap = snap
	now := time.Now()
	adopt := snap.Applied.Gen != s.adoptedGen
	applied := s.appliedLocked()
	named := map[string]bool{}
	for _, v := range snap.Views {
		named[v.Name] = true
		if v.Dropped {
			continue
		}
		r := s.bindLocked(v, applied)
		if r == nil {
			continue
		}
		s.stampLocked(r, v, snap, now)
		if adopt {
			s.adoptLocked(r, v, applied)
		}
	}
	if adopt {
		s.adoptedGen = snap.Applied.Gen
		s.wakeWatchesLocked()
	}
	// A record the loop no longer has goes: a dismissed copy with its
	// logs, a copy a reload dropped, or a configured server the config
	// removed once its run is gone.
	for name, r := range s.recs {
		if named[name] {
			continue
		}
		if _, configured := applied.Server(name); configured && r.temp == nil {
			continue
		}
		delete(s.recs, name)
		if lb := s.logBufs[name]; lb != nil {
			delete(s.logBufs, name)
			if r.temp != nil {
				_ = seglog.RemoveAll(s.logDir, name) // no run of it is left to write
			}
		}
	}
	for id, info := range snap.Runs {
		if w := s.watches[id]; w == nil && s.started && info.Phase == loop.Live && info.Held && info.Running && !info.Stopping {
			s.watchRunLocked(id, info)
		}
	}
	for id, w := range s.watches {
		if _, live := snap.Runs[id]; !live {
			w.stop()
			delete(s.watches, id)
		}
	}
	s.activeLocked(snap)
	s.mu.Unlock()
	s.changes.Notify()
}

// adoptLocked gives a configured record the definition the applied
// configuration holds for it, once a new generation applied, and syncs its
// schedule. A server enabled now computes its next run from now, so a run
// due while it was disabled is skipped. A copy keeps the definition it was
// stamped with.
func (s *Supervisor) adoptLocked(r *rec, v loop.View, applied *config.Config) {
	cur := v.Schedule
	sv, ok := config.Server{}, false
	if applied != nil {
		sv, ok = applied.Server(v.Name)
	}
	if ok && r.temp == nil {
		if !r.cfg.Enabled && sv.Enabled {
			cur = loop.ScheduleState{Expr: v.Schedule.Expr, Last: v.Schedule.Last}
		}
		r.cfg = sv
	}
	s.setScheduleLocked(r, v, cur, s.now())
}

// stampLocked binds the run and records the wall-clock times of view changes.
func (s *Supervisor) stampLocked(r *rec, v loop.View, snap *host.Snapshot, now time.Time) {
	if v.Run != "" && v.Run != r.boundRun {
		r.runDiagnostics = runDiagnostics{boundRun: v.Run}
	}
	if r.temp != nil && v.Definition != "" {
		// The loop keeps only definitions the shell admitted, so one that
		// does not decode is not a case to act on: the one in use stays.
		if t, err := decodeTemporary(v.Definition); err == nil {
			r.temp, r.cfg = t, t.Config
		}
	}
	if v.RestartPending && v.Retries != r.restartRetries {
		d := min(time.Duration(loop.RestartDelay)<<max(v.Retries-1, 0), time.Duration(loop.MaxBackoff))
		r.restartAt, r.restartRetries = now.Add(d), v.Retries
	}
	if !v.RestartPending {
		r.restartAt, r.restartRetries = time.Time{}, 0
	}
	if info, ok := snap.Runs[v.Run]; ok && info.Ready && info.Lost == "" && r.readyAt.IsZero() {
		r.readyAt = now
		r.missingSince, r.listenPorts = time.Time{}, nil
		s.requestExposureLocked()
	}
}

// activeLocked keeps the ports of starting and running servers for
// WantsPort.
func (s *Supervisor) activeLocked(snap *host.Snapshot) {
	active := map[int]bool{}
	for _, v := range snap.Views {
		if v.Status != loop.Starting && v.Status != loop.Running && !v.Starting {
			continue
		}
		if info, ok := snap.Runs[v.Run]; ok {
			active[info.Port] = true
		} else if r := s.recs[v.Name]; r != nil && !v.Dropped {
			active[r.cfg.Port] = true
		}
	}
	delete(active, 0)
	s.activePorts.Store(&active)
}

// liveRunLocked returns the record name resolves to, its view and its
// live run's id and info; the run is "" when none holds the name.
func (s *Supervisor) liveRunLocked(name string) (*rec, loop.View, loop.RunID, host.RunInfo) {
	v, ok := s.snap.View(name)
	if !ok || v.Dropped {
		return nil, v, "", host.RunInfo{}
	}
	r := s.recs[name]
	info, live := s.snap.Runs[v.Run]
	if !live || (info.Phase != loop.Live && info.Phase != loop.Spawning) {
		return r, v, "", host.RunInfo{}
	}
	return r, v, v.Run, info
}

// metaLocked is the definition run started with, else nil.
func (s *Supervisor) metaLocked(run loop.RunID) *runMeta { return s.metaIn(s.snap, run) }

// decodedMeta is a run's meta and the text it was decoded from.
type decodedMeta struct {
	raw  string
	meta *runMeta
}

// metaIn is the shell's part of run's spec as snap holds it, nil when
// snap has no such run or its meta does not decode. The result is shared
// by every caller: read it, never change it. The caller holds s.mu.
func (s *Supervisor) metaIn(snap *host.Snapshot, run loop.RunID) *runMeta {
	info, ok := snap.Runs[run]
	if !ok {
		return nil
	}
	if d, ok := s.metas[run]; ok && d.raw == info.Meta {
		return d.meta
	}
	m := decodeMeta(json.RawMessage(info.Meta))
	if s.metas == nil {
		s.metas = map[loop.RunID]decodedMeta{}
	}
	if len(s.metas) > len(s.snap.Runs)+32 {
		// Runs that ended leave the snapshot; their entries go with them.
		for id := range s.metas {
			if _, ok := s.snap.Runs[id]; !ok {
				delete(s.metas, id)
			}
		}
	}
	s.metas[run] = decodedMeta{info.Meta, m}
	return m
}

// stale reports whether r's live run, started from m, runs another
// definition or launch than r's now.
func (r *rec) stale(m *runMeta, cfg *config.Config, base []string, volatile map[string]bool) bool {
	if m == nil {
		return false
	}
	if launchSettingsOf(m.Def, m.Shell) != launchSettingsOf(r.cfg, cfg.Shell) {
		return true
	}
	l := m.Inputs
	if l == nil {
		return false
	}
	if !slices.Equal(l.Path, cfg.PathPrepend) || !maps.Equal(l.Env, cfg.Env) || !maps.Equal(m.Def.Env, r.cfg.Env) {
		return true
	}
	if r.detected != nil && *r.detected != l.Detect {
		return true
	}
	// Until the login environment has been read, it cannot be compared.
	return base != nil && !shellenv.Same(l.Base, base, volatile)
}

// ActivePort is the port a server's live process uses, which can differ from
// the configured one until a restart applies an edit.
func (s *Supervisor) ActivePort(name string) (int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, _, run, info := s.liveRunLocked(name)
	if r == nil {
		return 0, false
	}
	if run != "" {
		return info.Port, true
	}
	return r.cfg.Port, true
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
	return s.snap.View(name)
}

// currentLocked is the record name resolves to, nil for none.
func (s *Supervisor) currentLocked(name string) *rec {
	if v, ok := s.snap.View(name); ok && !v.Dropped {
		return s.recs[name]
	}
	return nil
}

// Definitions returns the definitions of configured and temporary servers,
// each temporary server after its origin.
func (s *Supervisor) Definitions() []config.Server {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []config.Server
	for _, v := range s.snap.Views {
		if r := s.recs[v.Name]; r != nil && !v.Dropped {
			out = append(out, r.cfg)
		}
	}
	return out
}

// Lookup returns the definition of any server the supervisor knows,
// configured or temporary.
func (s *Supervisor) Lookup(name string) (config.Server, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.currentLocked(name); r != nil {
		return r.cfg, true
	}
	return config.Server{}, false
}

// Known says the loop holds a record of name: a configured server, a
// temporary copy, or a removed record that still holds a run. A stop by
// name reaches each of them.
func (s *Supervisor) Known(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.snap == nil {
		return false
	}
	for _, v := range s.snap.Views {
		if v.Name == name {
			return true
		}
	}
	return false
}
