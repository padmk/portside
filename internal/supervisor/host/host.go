// Package host is the goroutine that owns the lifecycle loop's State
// (Host), the executor that carries out the loop's effects on the machine
// (exec.go), the snapshots readers see, and the stop-all built on them.
package host

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/padmk/portside/internal/shim"
	"github.com/padmk/portside/internal/supervisor/loop"
	"github.com/padmk/portside/internal/supervisor/runview"
	"github.com/padmk/portside/internal/supervisor/shimclient"
)

// clock is the host's time: Now for the deadlines of the loop's timers and
// the stamps of its events, and a timer that wakes the host at the earliest
// one.
type clock interface {
	Now() time.Time
	// Timer returns a channel that receives once d has passed, and a
	// function that stops it.
	Timer(d time.Duration) (<-chan time.Time, func() bool)
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func (realClock) Timer(d time.Duration) (<-chan time.Time, func() bool) {
	t := time.NewTimer(d)
	return t.C, t.Stop
}

// Config is what the host and its executor need besides the loop's
// Config. The hooks may be nil.
type Config struct {
	// Shims is the shims directory; Exe the executable that runs
	// "shim <dir>".
	Shims, Exe string
	// Launcher is shimclient.DetectLauncher's choice; with LaunchErr set
	// every start fails at its staging with that error.
	Launcher  shimclient.Launcher
	LaunchErr error
	// Boot is this boot's id, "" when it could not be read.
	Boot string
	// Clock is the loop's time; nil is the real clock.
	Clock clock
	// Spec is called on the host goroutine when a Stage is emitted, with
	// the run and the launch it was admitted with. The function it returns
	// builds the spec on the effect's goroutine (the host fills in its id,
	// level, boot and launcher). A failure is the start's note. Nil fails
	// every start.
	Spec func(run loop.RunID, l loop.Launch) func() (shim.Spec, *loop.StageFailure)
	// Save writes the image of a Save durably. Nil writes nothing and
	// every save succeeds.
	Save func(loop.Save) error
	// Output receives a run's output for the display, including
	// the segment history seeded at inventory and live follower output.
	// Nil reads no output.
	Output func(run loop.RunID, server string, p []byte, history bool)
	// FireEffects is T4 (the daemon's log line, the notification and,
	// with Crash, on_crash); FireRecover fires on_recover; StartFailed
	// counts a start that failed before a run ran and runs on_crash.
	// Each runs on an effect's goroutine, with what the loop held when
	// the effect was emitted.
	FireEffects func(Fired)
	FireRecover func(loop.Run)
	StartFailed func(loop.StartFailed, loop.View)
	// Changed is called on the host goroutine with each snapshot it
	// publishes. It must not wait for the host.
	Changed func(*Snapshot)
}

// Fired is one run's T4: the effect, the run and its record's view as
// the loop held them when it emitted the effect.
type Fired struct {
	E    runview.FireEffects
	Run  loop.Run
	View loop.View
}

// host is the goroutine that owns a loop.State. It steps the loop with
// every input (a request, an effect's result, a frame, a due timer),
// carries out the effects through the executor (exec.go), answers the
// waiters and publishes a snapshot of the views. Every field below the
// channels belongs to the host goroutine.
type Host struct {
	cfg   Config
	clock clock
	in    chan func()
	done  chan struct{}
	ctx   context.Context
	stop  context.CancelFunc
	snap  atomic.Pointer[Snapshot]
	// fenced is set once the daemon accepted its shutdown (Fence): the
	// host admits no Start or Restart from then on.
	fenced atomic.Bool
	// connSeq numbers the connections; the dial goroutines take numbers.
	connSeq atomic.Uint64

	st         *loop.State
	waiters    map[loop.WaiterID]chan Answer
	nextWaiter loop.WaiterID
	// timers are the deadlines of the outstanding Arms, sorted by
	// deadline then id; wakeAt the deadline the wake timer is set for.
	timers   []timer
	wake     <-chan time.Time
	stopWake func() bool
	wakeAt   time.Time
	// ready holds the results of effects carried out on the host
	// goroutine, stepped before the next input.
	ready []loop.Event
	// The resources effects hand back: staged directories until their
	// launch, discard or lock close; open connections and their runs;
	// each run's spec and output followers until the loop forgets it.
	staged map[loop.RunID]*shimclient.Staged
	conns  map[uint64]liveConn
	runs   map[loop.RunID]*runState
}

type timer struct {
	id loop.EffectID
	at time.Time
}

type liveConn struct {
	run  loop.RunID
	conn *shimclient.Conn
}

// newHost builds the loop from lc, the image read from state.json (nil
// when missing or unreadable) and the inventory's entries, gives each
// found run its display, and starts the host goroutine, which first
// carries out New's effects.
func New(cfg Config, lc loop.Config, img *loop.Image, entries []shimclient.Entry) *Host {
	if cfg.Clock == nil {
		cfg.Clock = realClock{}
	}
	ctx, cancel := context.WithCancel(context.Background())
	h := &Host{
		cfg: cfg, clock: cfg.Clock, in: make(chan func(), 64), done: make(chan struct{}),
		ctx: ctx, stop: cancel,
		waiters: map[loop.WaiterID]chan Answer{},
		staged:  map[loop.RunID]*shimclient.Staged{},
		conns:   map[uint64]liveConn{},
		runs:    map[loop.RunID]*runState{},
	}
	found := make([]runview.Found, len(entries))
	for i, e := range entries {
		found[i] = e.Found()
		if e.Err == nil {
			r := &runState{spec: e.Spec, out: newRunOutput()}
			if cfg.Output != nil {
				history, own, live := h.sinks(e.ID, e.Spec.Server, r.out)
				r.display = shimclient.Seed(e.Spec, RunDir(cfg.Shims, e.ID), history, own, live)
			}
			h.runs[e.ID] = r
		}
	}
	// Seed every buffer before any follower appends live output. Inventory
	// can contain more than one run directory for a server.
	for _, r := range h.runs {
		r.display.Poke()
	}
	var out loop.Out
	h.st, out = loop.New(lc, img, found)
	h.publish()
	go h.run(out)
	return h
}

// run is the host goroutine. Each time it wakes it steps every due timer
// in deadline order before it takes the next input, so a deadline never
// loses to an input that arrived after it fell due.
func (h *Host) run(initial loop.Out) {
	defer h.end()
	h.apply(initial)
	h.after()
	for !h.st.Closed() {
		if h.fireDue() {
			h.after()
		}
		if len(h.ready) > 0 {
			ev := h.ready[0]
			h.ready = h.ready[1:]
			h.Step(ev)
			h.after()
			continue
		}
		if h.st.Closed() {
			break
		}
		h.armWake()
		select {
		case f := <-h.in:
			if h.fireDue() {
				h.after()
			}
			f()
		case <-h.wake:
			h.wake, h.wakeAt = nil, time.Time{}
		}
		h.after()
	}
}

// end releases what the host holds once the loop is closed: the
// connections and followers left (each run's display drained first, in
// parallel), the wake timer and the dials under way. Posts from here on
// are dropped.
func (h *Host) end() {
	h.stop()
	if h.stopWake != nil {
		h.stopWake()
	}
	for n, c := range h.conns {
		_ = c.conn.Close()
		delete(h.conns, n)
	}
	var wg sync.WaitGroup
	for id, r := range h.runs {
		wg.Go(r.detach)
		delete(h.runs, id)
	}
	wg.Wait()
	h.publish()
	close(h.done)
}

// step steps the loop with ev and carries out what it returns.
func (h *Host) Step(ev loop.Event) { h.apply(h.st.Step(h.stamp(ev))) }

// stamp gives ev the host's time, the only time the loop is told.
func (h *Host) stamp(ev loop.Event) loop.Envelope {
	return loop.Envelope{At: h.clock.Now().UnixNano(), Ev: ev}
}

// answer steps the loop with the result of effect id, which hands over a
// resource: keep registers it when the loop accepts the result, drop
// releases it otherwise.
func (h *Host) answer(id loop.EffectID, ev loop.Event, keep, drop func()) {
	out := h.st.Step(h.stamp(ev))
	if out.Accepted == id {
		keep()
	} else {
		drop()
	}
	h.apply(out)
}

func (h *Host) apply(out loop.Out) {
	for _, e := range out.Effects {
		h.carry(e)
	}
	if len(out.Replies) > 0 {
		// Each answer carries the views of the step that gave it: they
		// show what answered it, whatever later steps publish.
		h.publish()
	}
	for _, r := range out.Replies {
		if ch, ok := h.waiters[r.Waiter]; ok {
			ch <- Answer{Outcome: h.withRunTail(r.Outcome), Snap: h.snap.Load()} // buffered for its one answer
			delete(h.waiters, r.Waiter)
		}
	}
}

// after runs after every input: the runs the loop forgot lose their
// followers, and the snapshot is published.
func (h *Host) after() {
	for id, r := range h.runs {
		if _, ok := h.st.Run(id); !ok {
			r.halt()
			delete(h.runs, id)
		}
	}
	h.publish()
}

// arm records an Arm's deadline.
func (h *Host) arm(id loop.EffectID, after loop.Duration) {
	t := timer{id: id, at: h.clock.Now().Add(time.Duration(after))}
	i, _ := slices.BinarySearchFunc(h.timers, t, func(a, b timer) int {
		if c := a.at.Compare(b.at); c != 0 {
			return c
		}
		return cmp.Compare(a.id, b.id)
	})
	h.timers = slices.Insert(h.timers, i, t)
}

// fireDue steps every timer whose deadline has passed, earliest first,
// and reports whether any fired.
func (h *Host) fireDue() bool {
	fired := false
	for len(h.timers) > 0 && !h.clock.Now().Before(h.timers[0].at) && !h.st.Closed() {
		t := h.timers[0]
		h.timers = h.timers[1:]
		h.Step(loop.Fired{ID: t.id})
		fired = true
	}
	return fired
}

// armWake sets the wake timer for the earliest deadline.
func (h *Host) armWake() {
	if len(h.timers) == 0 {
		return
	}
	at := h.timers[0].at
	if h.wake != nil && at.Equal(h.wakeAt) {
		return
	}
	if h.stopWake != nil {
		h.stopWake()
	}
	h.wake, h.stopWake = h.clock.Timer(at.Sub(h.clock.Now()))
	h.wakeAt = at
}
