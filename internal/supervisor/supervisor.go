// Package supervisor runs dev servers, each under a shim of its own, and
// tracks their lifecycle: start (with dependencies), readiness, graceful
// stop, crash handling with restart policies, resource usage and
// scrollback.
//
// Every lifecycle decision is made by the loop (package loop), which one
// goroutine, the host (package host), owns; its effects are carried out by
// the host's executor. Supervisor is the handle over the host and the
// shell around it: it posts requests and findings to the host, builds the
// views from the host's snapshots, and keeps what is not lifecycle state
// (definitions, temporary copies, hook streaks, schedules, watch scans,
// usage, listeners, scrollback) in its records under s.mu, which is never
// held while waiting for the host.
package supervisor

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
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
	"github.com/padmk/portside/internal/shim"
	"github.com/padmk/portside/internal/supervisor/host"
	"github.com/padmk/portside/internal/supervisor/loop"
	"github.com/padmk/portside/internal/supervisor/shimclient"
)

// ErrPortBusy means the server's port is held by a process Portside did not start.
var ErrPortBusy = errors.New("port is in use by another process")

// Supervisor owns all managed servers.
type Supervisor struct {
	h *host.Host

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
	snap *host.Snapshot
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
	// spec is the host's Spec hook: specFor, unless a test wraps it.
	spec func(loop.RunID, loop.Launch) func() (shim.Spec, *loop.StageFailure)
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
	s.spec = s.specFor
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
	h := host.New(host.Config{
		Shims: shims, Exe: exe, Launcher: launcher, LaunchErr: launchErr, Boot: boot,
		Spec: func(run loop.RunID, l loop.Launch) func() (shim.Spec, *loop.StageFailure) { return s.spec(run, l) },
		Save: s.save, Output: s.output,
		FireEffects: s.fireEffects, FireRecover: s.fireRecover, StartFailed: s.startFailed,
		Changed: s.took,
	}, loop.Config{
		Servers: configuredDefs(cfg), Global: cfg, Restore: cfg.Restore,
		Epoch: strconv.FormatInt(time.Now().UnixNano(), 36), Boot: boot,
	}, img, entries)
	s.mu.Lock()
	s.h, s.started = h, true
	s.mu.Unlock()
	s.took(h.Snapshot())
	// A schedule new to this daemon starts from the daemon's start, as its
	// next run did before the loop kept it.
	s.mu.Lock()
	s.syncSchedulesLocked()
	s.mu.Unlock()
	return s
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

// Subscribe returns a channel that receives a signal whenever state changes.
func (s *Supervisor) Subscribe() chan struct{} { return s.changes.Subscribe() }

// Unsubscribe stops change signals to ch.
func (s *Supervisor) Unsubscribe(ch chan struct{}) { s.changes.Unsubscribe(ch) }
