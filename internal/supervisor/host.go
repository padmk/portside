package supervisor

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/padmk/portside/internal/shim"
	"github.com/padmk/portside/internal/shim/core"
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

// Errors of a request to the host.
var (
	errHostClosed = errors.New(loop.ErrClosed)
	errNoAnswer   = errors.New("the daemon did not answer in time")
)

// hostConfig is what the host and its executor need besides the loop's
// Config. The hooks may be nil.
type hostConfig struct {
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
	FireEffects func(fired)
	FireRecover func(loop.Run)
	StartFailed func(loop.StartFailed, loop.View)
	// Changed is called on the host goroutine with each snapshot it
	// publishes. It must not wait for the host.
	Changed func(*hostSnapshot)
}

// fired is one run's T4: the effect, the run and its record's view as
// the loop held them when it emitted the effect.
type fired struct {
	E    runview.FireEffects
	Run  loop.Run
	View loop.View
}

// host is the goroutine that owns a loop.State. It steps the loop with
// every input (a request, an effect's result, a frame, a due timer),
// carries out the effects through the executor (exec.go), answers the
// waiters and publishes a snapshot of the views. Every field below the
// channels belongs to the host goroutine.
type host struct {
	cfg   hostConfig
	clock clock
	in    chan func()
	done  chan struct{}
	ctx   context.Context
	stop  context.CancelFunc
	snap  atomic.Pointer[hostSnapshot]
	// connSeq numbers the connections; the dial goroutines take numbers.
	connSeq atomic.Uint64

	st         *loop.State
	waiters    map[loop.WaiterID]chan loop.Outcome
	nextWaiter loop.WaiterID
	// timers are the deadlines of the outstanding Arms, sorted by
	// deadline then id; wakeAt the deadline the wake timer is set for.
	timers   []hostTimer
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
	conns  map[uint64]hostConn
	runs   map[loop.RunID]*hostRun
}

type hostTimer struct {
	id loop.EffectID
	at time.Time
}

type hostConn struct {
	run  loop.RunID
	conn *shimclient.Conn
}

// hostRun is what the host keeps of a run beside the loop: its spec, its
// output followers and its own output for the terminal streams bound to
// it. A run being staged has its output but no spec or display yet.
type hostRun struct {
	spec    shim.Spec
	display *shimclient.Follower
	ready   *shimclient.Follower
	out     *runOutput
}

// halt stops following a run the loop forgot; its output is final.
func (r *hostRun) halt() {
	r.display.Halt()
	r.ready.Halt()
	r.out.end(EndRunEnded)
}

// detach stops following a run that goes on without this daemon: the
// display first reads what the run has written so far, then the run's
// streams end as detached, never as ended.
func (r *hostRun) detach() {
	r.ready.Halt()
	r.display.Finish()
	r.out.end(EndDetached)
}

// hostSnapshot is the host's state as readers see it, published after
// every input the host handled that changed it. Changed is closed when a
// newer snapshot replaces it.
type hostSnapshot struct {
	// Applied is the configuration the views were made under, with its
	// revision and error.
	Applied loop.AppliedConfig
	Views   []loop.View
	// Runs are the runs the views name.
	Runs    map[loop.RunID]runInfo
	Closed  bool
	changed chan struct{}
}

// runInfo is what readers see of a run: plain values.
type runInfo struct {
	Server string
	// Record is the record the run belongs to.
	Record loop.RecordID
	Phase  loop.Phase
	// Held: a proven session; Running: its last status shows the child
	// running, PGID its process group.
	Held, Running bool
	PGID          int
	Port          int
	// Ready is the run view's readiness latch; Lost why a ready run
	// stopped answering.
	Ready bool
	Lost  string
	// Stopping: a stop is under way; Expired: its deadline passed with
	// the run still there.
	Stopping, Expired bool
	// Meta is the shell's part of the run's spec.
	Meta string
}

// view returns the view of the record name resolves to, else of a
// dropped record of that name.
func (s *hostSnapshot) view(name string) (loop.View, bool) { return viewNamed(s.Views, name) }

func viewNamed(views []loop.View, name string) (loop.View, bool) {
	var found loop.View
	ok := false
	for _, v := range views {
		if v.Name == name && (!ok || found.Dropped) {
			found, ok = v, true
		}
	}
	return found, ok
}

// Changed is closed once a newer snapshot is published.
func (s *hostSnapshot) Changed() <-chan struct{} { return s.changed }

// newHost builds the loop from lc, the image read from state.json (nil
// when missing or unreadable) and the inventory's entries, gives each
// found run its display, and starts the host goroutine, which first
// carries out New's effects.
func newHost(cfg hostConfig, lc loop.Config, img *loop.Image, entries []shimclient.Entry) *host {
	if cfg.Clock == nil {
		cfg.Clock = realClock{}
	}
	ctx, cancel := context.WithCancel(context.Background())
	h := &host{
		cfg: cfg, clock: cfg.Clock, in: make(chan func(), 64), done: make(chan struct{}),
		ctx: ctx, stop: cancel,
		waiters: map[loop.WaiterID]chan loop.Outcome{},
		staged:  map[loop.RunID]*shimclient.Staged{},
		conns:   map[uint64]hostConn{},
		runs:    map[loop.RunID]*hostRun{},
	}
	found := make([]runview.Found, len(entries))
	for i, e := range entries {
		found[i] = e.Found()
		if e.Err == nil {
			r := &hostRun{spec: e.Spec, out: newRunOutput()}
			if cfg.Output != nil {
				history, own, live := h.sinks(e.ID, e.Spec.Server, r.out)
				r.display = shimclient.Seed(e.Spec, runDir(cfg.Shims, e.ID), history, own, live)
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
func (h *host) run(initial loop.Out) {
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
			h.step(ev)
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
func (h *host) end() {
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
func (h *host) step(ev loop.Event) { h.apply(h.st.Step(h.stamp(ev))) }

// stamp gives ev the host's time, the only time the loop is told.
func (h *host) stamp(ev loop.Event) loop.Envelope {
	return loop.Envelope{At: h.clock.Now().UnixNano(), Ev: ev}
}

// answer steps the loop with the result of effect id, which hands over a
// resource: keep registers it when the loop accepts the result, drop
// releases it otherwise.
func (h *host) answer(id loop.EffectID, ev loop.Event, keep, drop func()) {
	out := h.st.Step(h.stamp(ev))
	if out.Accepted == id {
		keep()
	} else {
		drop()
	}
	h.apply(out)
}

func (h *host) apply(out loop.Out) {
	for _, e := range out.Effects {
		h.carry(e)
	}
	if len(out.Replies) > 0 {
		// A waiter that wakes reads the views: they show what answered it.
		h.publish()
	}
	for _, r := range out.Replies {
		if ch, ok := h.waiters[r.Waiter]; ok {
			ch <- h.withRunTail(r.Outcome) // buffered for its one answer
			delete(h.waiters, r.Waiter)
		}
	}
}

// withRunTail is o with the last lines of the run that ended or failed
// it (Outcome.Run): that run's own output, final once its end is known.
func (h *host) withRunTail(o loop.Outcome) loop.Outcome {
	hr := h.runs[o.Run]
	if o.Run == "" || o.Kind == loop.OK || hr == nil {
		return o
	}
	if tail := hr.out.lb.Tail(5, 240); len(tail) > 0 {
		o.Err = strings.TrimSpace(o.Err + "\n" + strings.Join(tail, "\n"))
	}
	return o
}

// after runs after every input: the runs the loop forgot lose their
// followers, and the snapshot is published.
func (h *host) after() {
	for id, r := range h.runs {
		if _, ok := h.st.Run(id); !ok {
			r.halt()
			delete(h.runs, id)
		}
	}
	h.publish()
}

func (h *host) publish() {
	next := &hostSnapshot{Applied: h.st.Applied(), Views: h.st.Views(), Runs: map[loop.RunID]runInfo{}, Closed: h.st.Closed(), changed: make(chan struct{})}
	for _, v := range next.Views {
		if r, ok := h.st.Run(v.Run); ok {
			info := runInfo{
				Server: r.Server, Record: r.Record, Phase: r.Phase, Held: r.Held, Running: r.Held && r.Snap.Phase == core.Running,
				PGID: r.Snap.PGID, Port: r.Def.Port, Ready: r.Ready, Lost: r.Lost,
				Stopping: r.Stop != nil, Expired: r.Stop != nil && r.Stop.Expired,
			}
			if hr := h.runs[r.ID]; hr != nil {
				info.Meta = string(hr.spec.Meta)
			}
			next.Runs[r.ID] = info
		}
	}
	prev := h.snap.Load()
	if prev != nil && prev.Closed == next.Closed && prev.Applied == next.Applied && slices.Equal(prev.Views, next.Views) && maps.Equal(prev.Runs, next.Runs) {
		return
	}
	h.snap.Store(next)
	if prev != nil {
		close(prev.changed)
	}
	if h.cfg.Changed != nil {
		h.cfg.Changed(next)
	}
}

// snapshot is the last published snapshot.
func (h *host) snapshot() *hostSnapshot { return h.snap.Load() }

// arm records an Arm's deadline.
func (h *host) arm(id loop.EffectID, after loop.Duration) {
	t := hostTimer{id: id, at: h.clock.Now().Add(time.Duration(after))}
	i, _ := slices.BinarySearchFunc(h.timers, t, func(a, b hostTimer) int {
		if c := a.at.Compare(b.at); c != 0 {
			return c
		}
		return cmp.Compare(a.id, b.id)
	})
	h.timers = slices.Insert(h.timers, i, t)
}

// fireDue steps every timer whose deadline has passed, earliest first,
// and reports whether any fired.
func (h *host) fireDue() bool {
	fired := false
	for len(h.timers) > 0 && !h.clock.Now().Before(h.timers[0].at) && !h.st.Closed() {
		t := h.timers[0]
		h.timers = h.timers[1:]
		h.step(loop.Fired{ID: t.id})
		fired = true
	}
	return fired
}

// armWake sets the wake timer for the earliest deadline.
func (h *host) armWake() {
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

// post hands f to the host goroutine; false when the host has ended.
func (h *host) post(f func()) bool {
	select {
	case h.in <- f:
		return true
	case <-h.done:
		return false
	}
}

// waiter registers a new waiter on the host goroutine.
func (h *host) waiter() (loop.WaiterID, <-chan loop.Outcome) {
	h.nextWaiter++
	ch := make(chan loop.Outcome, 1)
	h.waiters[h.nextWaiter] = ch
	return h.nextWaiter, ch
}

// call runs f on the host goroutine and returns its result, waiting
// until deadline; the snapshot is published before, so the caller reads
// views that show what f did. A result that comes later is dropped with
// its channel. A request the host reaches after deadline is not run: its
// caller has already given up. One that started before deadline may still
// finish after it.
func call[T any](h *host, deadline time.Time, f func(*host) T) (T, error) {
	var zero T
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	ch := make(chan T, 1)
	select {
	case h.in <- func() {
		if time.Now().After(deadline) {
			return
		}
		v := f(h)
		h.after()
		ch <- v
	}:
	case <-h.done:
		return zero, errHostClosed
	case <-timer.C:
		return zero, errNoAnswer
	}
	select {
	case v := <-ch:
		return v, nil
	case <-h.done:
		select {
		case v := <-ch: // f ran before the host ended
			return v, nil
		default:
			return zero, errHostClosed
		}
	case <-timer.C:
		return zero, errNoAnswer
	}
}

// ask steps the loop with the event mk builds for a new waiter and waits
// for the loop's answer until deadline.
func (h *host) ask(deadline time.Time, mk func(loop.WaiterID) loop.Event) (loop.Outcome, error) {
	ch, err := call(h, deadline, func(h *host) <-chan loop.Outcome {
		id, ch := h.waiter()
		h.step(mk(id))
		return ch
	})
	if err != nil {
		return loop.Outcome{}, err
	}
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case o := <-ch:
		return o, nil
	case <-h.done:
		select {
		case o := <-ch: // the loop answers every waiter before it closes
			return o, nil
		default:
			return loop.Outcome{}, errHostClosed
		}
	case <-timer.C:
		return loop.Outcome{}, errNoAnswer
	}
}

// close asks the loop to close and waits until the host has ended or
// deadline passed.
func (h *host) close(deadline time.Time) error {
	o, err := h.ask(deadline, func(w loop.WaiterID) loop.Event { return loop.Close{Waiter: w} })
	if errors.Is(err, errHostClosed) {
		return nil
	}
	if err != nil {
		return err
	}
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case <-h.done:
	case <-timer.C:
		return errNoAnswer
	}
	if o.Kind != loop.OK {
		return errors.New(o.Err)
	}
	return nil
}

// terminal is the connection a terminal stream bound to run of record rec
// writes to: the one the loop admits for that run now (loop.Terminal),
// nil when it admits none. Host goroutine only.
func (h *host) terminal(rec loop.RecordID, run loop.RunID) *shimclient.Conn {
	n, ok := h.st.Terminal(rec, run)
	if !ok {
		return nil
	}
	c, ok := h.conns[n]
	if !ok || c.run != run {
		return nil
	}
	return c.conn
}

// output is run's own output, for a terminal stream bound to it, while
// the loop holds the run for record rec; nil otherwise. Host goroutine
// only.
func (h *host) output(rec loop.RecordID, run loop.RunID) *runOutput {
	r, ok := h.st.Run(run)
	hr := h.runs[run]
	if !ok || r.Record != rec || hr == nil {
		return nil
	}
	return hr.out
}

// clearOutput empties the own output of every run the loop holds for
// record rec. Host goroutine only.
func (h *host) clearOutput(rec loop.RecordID) {
	for id, hr := range h.runs {
		if r, ok := h.st.Run(id); ok && r.Record == rec {
			hr.out.lb.Clear()
		}
	}
}

// watchReady scans run's output for its ready_log line from child.json's
// logStart; matched runs once, on the follower's goroutine, for the
// first line match accepts. It reads the run's files on the caller's
// goroutine and waits for the host until deadline.
func (h *host) watchReady(deadline time.Time, run loop.RunID, match func(line string) bool, matched func()) error {
	spec, err := call(h, deadline, func(h *host) *shim.Spec {
		// A run still being staged has no spec yet; it is not running either.
		if r := h.runs[run]; r != nil && r.ready == nil && r.spec.ID != "" {
			spec := r.spec
			return &spec
		}
		return nil
	})
	if err != nil {
		return err
	}
	if spec == nil {
		return nil // gone, or scanned already
	}
	f, err := shimclient.WatchReady(runDir(h.cfg.Shims, run), *spec, match, matched)
	if err != nil {
		return err
	}
	kept, err := call(h, deadline, func(h *host) bool {
		if r := h.runs[run]; r != nil && r.ready == nil && r.spec.ID != "" {
			r.ready = f
			return true
		}
		return false
	})
	if err != nil || !kept {
		f.Halt() // a follower installed after the deadline is halted with its run
	}
	return err
}

// sinks are the display sinks of run: history takes the server's earlier
// output for its log, own the part of that history the run wrote itself,
// for out, and live what the run writes from now on, for both.
func (h *host) sinks(run loop.RunID, server string, out *runOutput) (history, own, live func([]byte)) {
	put := h.cfg.Output
	history = func(p []byte) { put(run, server, p, true) }
	own = func(p []byte) { out.lb.AppendHistory(p) }
	live = func(p []byte) {
		put(run, server, p, false)
		_, _ = out.lb.Write(p)
	}
	return history, own, live
}
