// Package supervisor runs dev servers, each under a shim of its own, and
// tracks their lifecycle: start (with dependencies), readiness, graceful
// stop, crash handling with restart policies, resource usage and
// scrollback.
//
// Every lifecycle decision is made by the loop (package loop), which one
// goroutine, the host (host.go), owns; its effects are carried out by the
// executor (exec.go). Supervisor is the handle over the host and the
// shell around it: it posts requests and findings to the host, builds the
// views from the host's snapshots, and keeps what is not lifecycle state
// (definitions, temporary copies, hook streaks, schedules, watch scans,
// usage, listeners, scrollback) in its records under s.mu, which is never
// held while waiting for the host.
package supervisor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/padmk/portside/internal/app"
	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/logbuf"
	"github.com/padmk/portside/internal/notify"
	"github.com/padmk/portside/internal/paths"
	"github.com/padmk/portside/internal/ports"
	"github.com/padmk/portside/internal/shellenv"
	"github.com/padmk/portside/internal/shim/seglog"
	"github.com/padmk/portside/internal/supervisor/loop"
	"github.com/padmk/portside/internal/supervisor/shimclient"
)

// Status is the lifecycle state of a server.
type Status string

const (
	Stopped  Status = "stopped"  // not running
	Starting Status = "starting" // process alive, not yet accepting connections
	Running  Status = "running"  // process alive and ready
	Stopping Status = "stopping" // stop requested, waiting for exit
	Crashed  Status = "crashed"  // exited with an error
	Exited   Status = "exited"   // exited cleanly on its own
	Blocked  Status = "blocked"  // could not start: port taken by another process
)

// ErrPortBusy means the server's port is held by a process Portside did not start.
var ErrPortBusy = errors.New("port is in use by another process")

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

// Supervisor owns all managed servers.
type Supervisor struct {
	h *host

	mu sync.Mutex
	// outbox holds the hook and schedule results for the loop, which flush
	// delivers in order; flushing says a flush is running.
	outbox   []loop.Event
	flushing bool
	recs     map[string]*rec
	watches  map[loop.RunID]*runWatch
	logBufs  map[string]*logbuf.LogBuffer
	// snap is the host's last snapshot the shell has taken in. It carries
	// the applied configuration, which is read through appliedLocked.
	snap *hostSnapshot
	// adoptedGen is the applied generation whose definitions the configured
	// records hold (see adoptLocked).
	adoptedGen uint64
	// started is set once the host exists; before, snapshots only stamp.
	started bool
	// ending is set once the shutdown began: starts are refused and
	// nothing more is written but the loop's final save. shutdown is its
	// answer.
	ending   bool
	shutdown <-chan struct{}
	saveErr  string // why the last state write failed; "" when it worked
	// hasImage: the state file was read and is valid; keepFailed: an unreadable state file could not
	// be kept, so no save may replace it.
	hasImage, keepFailed bool
	unreadable           string // why the previous state could not be read; "" when it was

	tempMu   sync.Mutex // serializes creating temporary servers
	env      shellenv.Cache
	logDir   string
	state    string
	changes  notify.Signals
	notifier func(title, msg string)
	selfPID  int
	// release frees a port this daemon holds for another purpose before a
	// server that needs it starts.
	release func(context.Context, int)
	// publishedPort reports whether a running container of a server's
	// compose project publishes a port, for when the listener's owner is
	// hidden (a root docker-proxy).
	publishedPort func(server string, port int) bool
	// forwarded reports a port this daemon forwards to another computer,
	// and that computer's name.
	forwarded func(port int) (string, bool)
	// desktopClients counts connected apps that show crash notifications
	// themselves; while any is connected the daemon stays quiet.
	desktopClients int
	// usageWatchers counts connected clients that show resource usage now;
	// while there are none, usage is sampled every IdleSampleInterval.
	usageWatchers int
	// sampleNow asks Run for a sample at once (buffered, holds one request).
	sampleNow chan struct{}
	// exposureWanted asks Run to read listening addresses at once;
	// exposureAt is when it last did (see checkExposure).
	exposureWanted bool
	exposureAt     time.Time
	// tailnet gives this machine's Tailscale addresses (see SetTailnet).
	tailnet ports.TailnetAddrs
	// activePorts holds the ports of servers that are starting or running,
	// updated on every change, for readers that must not take mu.
	activePorts atomic.Pointer[map[int]bool]
	// now is the wall clock that schedules follow.
	now func() time.Time
	// processes reads the process table for usage samples.
	processes func(context.Context) map[int]procSample
	// watchEvery and watchQuiet are WatchInterval and WatchQuiet, and
	// watchLimit WatchFileLimit, unless a test sets others; watchWake wakes
	// an idle runWatches after a config change.
	watchEvery time.Duration
	watchQuiet time.Duration
	watchLimit int
	watchWake  chan struct{}
}

// AddDesktopClient registers a client that notifies the user itself and
// returns a function that unregisters it.
func (s *Supervisor) AddDesktopClient() func() {
	s.mu.Lock()
	s.desktopClients++
	s.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			s.desktopClients--
			s.mu.Unlock()
		})
	}
}

// Inventory is what a daemon's start reads of the run directories before
// it chooses any port or admits any start (design 6.4, step 5): the sweep
// of the shims directory, then every run directory's spec.json. It is
// local file I/O only.
type Inventory struct {
	shims   string
	entries []shimclient.Entry
	// err is why the shims directory could not be read.
	err error
}

// ReadInventory sweeps the shims directory below stateDir and reads every
// run directory in it.
func ReadInventory(stateDir string) Inventory {
	inv := Inventory{shims: paths.ShimsDir(stateDir)}
	if err := os.MkdirAll(inv.shims, paths.DirMode); err != nil {
		log.Printf("state: %v", err) // the starts that need it fail and say why
	}
	if err := shimclient.Sweep(inv.shims); err != nil {
		log.Printf("shims: sweep: %v", err) // what it leaves is swept at the next start
	}
	inv.entries, inv.err = shimclient.Inventory(inv.shims)
	return inv
}

// Listed fails when the shims directory could not be listed: then no run
// is known, not none (known limit L47), and a daemon chooses no port and
// starts nothing until it can be read. The error says what to do.
func (inv Inventory) Listed() error {
	if inv.err == nil {
		return nil
	}
	return fmt.Errorf("cannot list the run directories in %s (%w), so the servers that may still run are not known; the daemon starts nothing and takes no port until it can be read; `%s doctor` checks it", paths.ShortenHome(inv.shims), inv.err, app.ID)
}

// Ports reports the ports the runs found were launched on, which no
// automatic port may take while they live.
func (inv Inventory) Ports() func(port int) bool {
	held := map[int]bool{}
	for _, e := range inv.entries {
		if e.Err == nil && e.Spec.Port > 0 {
			held[e.Spec.Port] = true
		}
	}
	return func(port int) bool { return held[port] }
}

// Unreadable names what the inventory could not read: the shims
// directory, or each run directory whose spec.json it could not read,
// with why. Such a run shows as a removed server's run that is never
// signalled, and its port is not known.
func (inv Inventory) Unreadable() []string {
	if inv.err != nil {
		return []string{paths.ShortenHome(inv.shims) + ": " + inv.err.Error()}
	}
	var out []string
	for _, e := range inv.entries {
		if e.Err != nil {
			out = append(out, paths.ShortenHome(runDir(inv.shims, e.ID))+": "+e.Err.Error())
		}
	}
	return out
}

// New creates a supervisor for cfg that serves at once. Its state goes
// below stateDir: the state file, the shims directory with a run
// directory per run, and the servers' logs. It sweeps the shims directory,
// reads every run directory and the state file, and starts the loop,
// which shows the runs it finds and, when the config restores, starts the
// servers the state file wants.
func New(cfg *config.Config, stateDir string) *Supervisor {
	return newWithClock(cfg, stateDir, time.Now, ReadInventory(stateDir))
}

// Open is New for a daemon's start: it takes the inventory the daemon read
// before it chose its ports.
func Open(cfg *config.Config, stateDir string, inv Inventory) *Supervisor {
	return newWithClock(cfg, stateDir, time.Now, inv)
}

// newWithClock is New with now as the wall clock schedules follow and inv
// the inventory.
func newWithClock(cfg *config.Config, stateDir string, now func() time.Time, inv Inventory) *Supervisor {
	s := &Supervisor{
		recs:       map[string]*rec{},
		watches:    map[loop.RunID]*runWatch{},
		logBufs:    map[string]*logbuf.LogBuffer{},
		logDir:     paths.LogDir(stateDir),
		state:      statePath(stateDir),
		notifier:   Notify,
		selfPID:    os.Getpid(),
		sampleNow:  make(chan struct{}, 1),
		now:        now,
		processes:  sampleProcesses,
		watchEvery: WatchInterval,
		watchQuiet: WatchQuiet,
		watchLimit: WatchFileLimit,
		watchWake:  make(chan struct{}, 1),
	}
	if err := os.MkdirAll(s.logDir, paths.DirMode); err != nil {
		log.Printf("state: %v", err) // the starts that need it fail and say why
	}
	for _, why := range inv.Unreadable() {
		log.Printf("shims: cannot read %s; `%s doctor` names it", why, app.ID)
	}
	shims, entries := inv.shims, inv.entries
	launcher, launchErr := shimclient.DetectLauncher(stateDir)
	boot, _ := shimclient.BootID() // "": classify cannot tell a reboot from a loss
	exe, err := os.Executable()
	if err != nil && launchErr == nil {
		launchErr = fmt.Errorf("cannot find this program to start a server: %w", err)
	}

	img := s.load(cfg)
	for _, sv := range cfg.Servers {
		s.addRecLocked(sv, nil, hasRun(entries, sv.Name))
	}
	for _, c := range img.Copies {
		if _, configured := cfg.Server(c.Def.Name); configured {
			// The loop gives a configured server the name and keeps no copy
			// under it, so the copy's definition goes nowhere.
			continue
		}
		t, _ := decodeTemporary(c.Opaque) // readStateFile decoded every definition
		s.addRecLocked(t.Config, t, hasRun(entries, c.Def.Name))
	}
	h := newHost(hostConfig{
		Shims: shims, Exe: exe, Launcher: launcher, LaunchErr: launchErr, Boot: boot,
		Spec: s.specFor, Save: s.save, Output: s.output,
		FireEffects: s.fireEffects, FireRecover: s.fireRecover, StartFailed: s.startFailed,
		Changed: s.took,
	}, loop.Config{
		Servers: configuredDefs(cfg), Global: cfg, Restore: cfg.Restore,
		Epoch: strconv.FormatInt(time.Now().UnixNano(), 36), Boot: boot,
	}, img, entries)
	s.mu.Lock()
	s.h, s.started = h, true
	s.mu.Unlock()
	s.took(h.snapshot())
	// A schedule new to this daemon starts from the daemon's start, as its
	// next run did before the loop kept it.
	s.mu.Lock()
	s.syncSchedulesLocked()
	s.mu.Unlock()
	return s
}

// hasRun says the inventory found a run of server.
func hasRun(entries []shimclient.Entry, server string) bool {
	return slices.ContainsFunc(entries, func(e shimclient.Entry) bool { return e.Err == nil && e.Spec.Server == server })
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

// configuredDefs is what the loop reads of the configured servers.
func configuredDefs(cfg *config.Config) []loop.ServerDef {
	out := make([]loop.ServerDef, 0, len(cfg.Servers))
	for _, sv := range cfg.Servers {
		out = append(out, loopDef(cfg, sv))
	}
	return out
}

// loopDef is the part of a server's definition the loop reads, with cfg's
// top-level settings as they apply to it.
func loopDef(cfg *config.Config, sv config.Server) loop.ServerDef {
	policy := loop.RestartNo
	switch sv.Restart {
	case config.RestartOnFailure:
		policy = loop.RestartOnFailure
	case config.RestartAlways:
		policy = loop.RestartAlways
	}
	return loop.ServerDef{
		Name: sv.Name, Port: sv.Port, Restart: policy, Grace: loop.Duration(sv.Stop),
		DependsOn: slices.Clone(sv.DependsOn), Task: sv.Oneshot, Enabled: sv.Enabled,
		Digest: launchDigest(cfg, sv),
	}
}

// launchDigest stands for what a start's spec and readiness read of sv
// and of cfg's top-level settings (shell, login_env, path_prepend, and env
// merged with sv's as the launch merges them), so a reload that changes
// any of them restarts a run started from the old ones (the loop only
// compares it).
func launchDigest(cfg *config.Config, sv config.Server) string {
	h := sha256.New()
	fmt.Fprintf(h, "%q %q %d %q %q %q %d %q\n", sv.Dir, sv.Cmd, sv.Port, sv.Wrap, sv.Umask, sv.Health, sv.ReadyAfter, sv.ReadyLog)
	fmt.Fprintf(h, "%q %t %q\n", cfg.Shell, cfg.OwnEnv, cfg.PathPrepend)
	env := map[string]string{}
	maps.Copy(env, cfg.Env)
	maps.Copy(env, sv.Env)
	for _, k := range slices.Sorted(maps.Keys(env)) {
		fmt.Fprintf(h, "%q=%q\n", k, env[k])
	}
	return hex.EncodeToString(h.Sum(nil))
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

// logFor is the log buffer of name, created when missing.
func (s *Supervisor) logFor(name string) *logbuf.LogBuffer {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.logBufLocked(name)
}

// logBufLocked is the log buffer of name, created with no file read when
// missing.
func (s *Supervisor) logBufLocked(name string) *logbuf.LogBuffer {
	lb := s.logBufs[name]
	if lb == nil {
		lb = logbuf.New(s.logDir, name, false)
		s.logBufs[name] = lb
	}
	return lb
}

// output is the host's display sink: a run's output goes to its server's
// log buffer.
func (s *Supervisor) output(run loop.RunID, server string, p []byte, history bool) {
	lb := s.logFor(server)
	if history {
		lb.AppendHistory(p)
		return
	}
	_, _ = lb.Write(p)
}

// took takes in a snapshot the host published (on the host goroutine, or
// in New): it stamps the times the views changed, keeps the shell's
// records and run watchers in step with the loop's, and tells
// subscribers.
func (s *Supervisor) took(snap *hostSnapshot) {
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
func (s *Supervisor) stampLocked(r *rec, v loop.View, snap *hostSnapshot, now time.Time) {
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
func (s *Supervisor) activeLocked(snap *hostSnapshot) {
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

// changedLocked tells subscribers that the shell's data changed.
func (s *Supervisor) changedLocked() { s.changes.Notify() }

// SetPortRelease registers fn, called with a server's port before it starts.
func (s *Supervisor) SetPortRelease(fn func(context.Context, int)) {
	s.mu.Lock()
	s.release = fn
	s.mu.Unlock()
}

// SetPublishedPorts registers fn, which reports whether a running container
// of a server's compose project publishes a port.
func (s *Supervisor) SetPublishedPorts(fn func(server string, port int) bool) {
	s.mu.Lock()
	s.publishedPort = fn
	s.mu.Unlock()
}

// SetForwarded registers a nonblocking lookup of ports forwarded to another
// computer. Such a port is not probed for a stopped server (a connection
// would reach the other computer) and is shown as forwarded instead.
func (s *Supervisor) SetForwarded(fn func(port int) (string, bool)) {
	s.mu.Lock()
	s.forwarded = fn
	s.mu.Unlock()
}

// WantsPort reports whether a server here is starting or running on port.
// It takes no lock, so code holding its own lock while the supervisor
// calls into it (such as the port forwarding) can ask.
func (s *Supervisor) WantsPort(port int) bool {
	m := s.activePorts.Load()
	return m != nil && (*m)[port]
}

// forwardedFromLocked returns the computer a stopped server's port is
// forwarded to, or "".
func (s *Supervisor) forwardedFromLocked(r *rec, live bool) string {
	if s.forwarded == nil || live || r.cfg.Port <= 0 {
		return ""
	}
	name, _ := s.forwarded(r.cfg.Port)
	return name
}

// ConfigRead is the revision of the configuration file the loop last read
// and why that read did not parse ("" when it did), published with the
// configuration itself.
func (s *Supervisor) ConfigRead() (rev, errText string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snap.Applied.Rev, s.snap.Applied.Err
}

// Config returns the configuration currently applied.
func (s *Supervisor) Config() *config.Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.appliedLocked()
}

// appliedLocked is the configuration the latest snapshot applies.
func (s *Supervisor) appliedLocked() *config.Config { return globalOf(s.snap.Applied.Global) }

// globalOf is the applied configuration the loop holds unread; nil before any
// configuration was applied.
func globalOf(h any) *config.Config {
	cfg, _ := h.(*config.Config)
	return cfg
}

// Subscribe returns a channel that receives a signal whenever state changes.
func (s *Supervisor) Subscribe() chan struct{} { return s.changes.Subscribe() }

// Unsubscribe stops change signals to ch.
func (s *Supervisor) Unsubscribe(ch chan struct{}) { s.changes.Unsubscribe(ch) }

// liveRunLocked returns the record name resolves to, its view and its
// live run's id and info; the run is "" when none holds the name.
func (s *Supervisor) liveRunLocked(name string) (*rec, loop.View, loop.RunID, runInfo) {
	v, ok := s.snap.view(name)
	if !ok || v.Dropped {
		return nil, v, "", runInfo{}
	}
	r := s.recs[name]
	info, live := s.snap.Runs[v.Run]
	if !live || (info.Phase != loop.Live && info.Phase != loop.Spawning) {
		return r, v, "", runInfo{}
	}
	return r, v, v.Run, info
}

// metaLocked is the definition run started with, else nil.
func (s *Supervisor) metaLocked(run loop.RunID) *runMeta {
	info, ok := s.snap.Runs[run]
	if !ok {
		return nil
	}
	return decodeMeta(json.RawMessage(info.Meta))
}

// stale reports whether r's live run, started from m, runs another
// definition or launch than r's now.
func (r *rec) stale(m *runMeta, cfg *config.Config, base []string, volatile map[string]bool) bool {
	if m == nil {
		return false
	}
	a, b := m.Def, r.cfg
	if a.Cmd != b.Cmd || a.Dir != b.Dir || a.Port != b.Port || a.Health != b.Health || a.Wrap != b.Wrap || a.Umask != b.Umask || a.Oneshot != b.Oneshot || m.Shell != cfg.Shell {
		return true
	}
	l := m.Inputs
	if l == nil {
		return false
	}
	if !slices.Equal(l.Path, cfg.PathPrepend) || !maps.Equal(l.Env, cfg.Env) || !maps.Equal(a.Env, b.Env) {
		return true
	}
	if r.detected != nil && *r.detected != l.Detect {
		return true
	}
	// Until the login environment has been read, it cannot be compared.
	return base != nil && !shellenv.Same(l.Base, base, volatile)
}

// requestWait bounds a request that answers once the loop decided it
// without waiting for a run's stop: a start's launch, a reload.
const requestWait = 2 * time.Minute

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

// Logs returns the server's log buffer.
func (s *Supervisor) Logs(name string) (*logbuf.LogBuffer, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.recs[name]
	if r == nil {
		return nil, false
	}
	return r.logs, true
}

// ClearLogs empties a server's scrollback and the own output of every run
// the host holds for its record, so a terminal opened later replays none
// of it. The error says the scrollback was cleared but a run's own output
// may not be.
func (s *Supervisor) ClearLogs(name string) error {
	s.mu.Lock()
	r := s.recs[name]
	v, _ := s.snap.view(name)
	s.mu.Unlock()
	if r == nil {
		return nil
	}
	r.logs.Clear()
	defer s.changes.Notify()
	if v.ID == "" {
		return nil
	}
	if _, err := call(s.h, time.Now().Add(shimclient.IODeadline), func(h *host) bool { h.clearOutput(v.ID); return true }); err != nil {
		return fmt.Errorf("the log was cleared, but the running process's terminal output may not be: %w", err)
	}
	return nil
}
