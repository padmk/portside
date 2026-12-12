package runview

import (
	"slices"
	"strings"

	"github.com/padmk/portside/internal/shim/core"
)

// Mode is what the daemon process is doing.
type Mode uint8

const (
	Serving   Mode = iota // admitting spawns unless the inventory blocks
	Detaching             // detach: the core's final save, then exit (6.5)
	StopAll               // stop-all (6.5)
)

// Kind is a run's state in the daemon (section 5).
type Kind uint8

const (
	Reserved  Kind = iota + 1 // d1 and d2 of a spawn job
	Cancelled                 // reserved, and d2 publishes nothing
	Published                 // F0; the shim is being forked
	Launched                  // d3 and d4: the shim is forked, the dial loop runs
	Resolving                 // d4 ended without a session; classify decides the job's result
	Watched                   // Held while its session is proven, otherwise Recorded
	Ended                     // settlement T1 to T3
	Settled                   // F4 exists; T4's effects are out
)

// Session is where a run's one connection stands (section 3.5). Each
// value is a wait; Run.enter alone sets it.
type Session interface{ isSession() }

type (
	Idle struct{} // nothing is out

	Probing struct{} // the lock test and file reads are out
	// Dialing: a connection attempt with hello is out; In is what the
	// probe read.
	Dialing  struct{ In Inputs }
	Greeting struct {
		Conn uint64
		In   Inputs
	}
	// Proven: the hello was answered by this run. A signal request
	// (Run.Sig) in this phase awaits its ack on Conn.
	Proven struct{ Conn uint64 }
)

func (Idle) isSession()     {}
func (Probing) isSession()  {}
func (Dialing) isSession()  {}
func (Greeting) isSession() {}
func (Proven) isSession()   {}

// SigReq is the core's signal request: none while Sig is 0, not yet sent
// while N is 0. A sent one whose session ended before the ack is sent
// again with the same N, unless the next proven status shows it executed
// (section 4.2).
type SigReq struct {
	Sig core.Sig
	N   uint64
}

// Readiness is what the daemon knows of F2.
type Readiness uint8

const (
	NotReady Readiness = iota
	Creating           // CreateReady is out
	Ready
)

// TStep is the settlement step an Ended run is at (section 6.3).
type TStep uint8

const (
	T1      TStep = iota + 1 // the log is being read
	T2                       // Ended is offered; waiting for ExitApplied
	T3                       // CreateSettled is out
	T3Retry                  // CreateSettled failed; waiting for Retry
)

// Run is the daemon's view of one run directory.
type Run struct {
	ID, Server string
	Port       int
	// Record is the record the run was spawned for, or its spec names.
	Record string
	Kind   Kind
	// Unknown: the run was found with a spec.json that could not be read.
	// It stays recorded for the daemon's life, never held or classified.
	Unknown bool
	// Why is a Watched run's reason from its last classify while it is not
	// held.
	Why Why
	// Op numbers the session's waits; Session is the current one.
	Op      uint32
	Session Session
	// Snap is the last status of a proven session, as received. Acked is
	// the highest signal number an ack on a proven session showed
	// executed.
	Snap  core.Status
	Acked uint64
	Sig   SigReq
	// Floor is the highest number of a withdrawn request, which may have
	// been written: a later request is numbered above it.
	Floor uint64
	// Withdrawn is the last request withdrawn: a request for the same
	// signal reuses its number while the shim has not executed it, so
	// the shim executes the signal once.
	Withdrawn SigReq
	Ready     Readiness
	// Exit and T are an Ended run's evidence and settlement step; Crash
	// is the core's verdict for T4.
	Exit  Evidence
	T     TStep
	Crash bool
}

func (r *Run) lane() Lane { return Lane{r.ID} }
func (r *Run) try() Try   { return Try{Lane{r.ID}, r.Op} }

// enter starts a new wait in phase s. Results and timers of the wait
// carry its number, so leaving the phase makes all of them stale.
func (r *Run) enter(s Session) {
	r.Op++
	r.Session = s
}

// settleAt moves an ended run to settlement step t, a wait of its own: a
// retry timer of an earlier step is stale in it.
func (r *Run) settleAt(t TStep) {
	r.T = t
	r.enter(Idle{})
}

// Conn is the open connection of the run's session, or 0.
func (r *Run) Conn() uint64 {
	switch s := r.Session.(type) {
	case Greeting:
		return s.Conn
	case Proven:
		return s.Conn
	}
	return 0
}

// Held is whether the run's session is proven.
func (r *Run) Held() bool {
	_, ok := r.Session.(Proven)
	return ok
}

// Daemon is one daemon process.
type Daemon struct {
	Mode Mode
	Runs []Run
}

// Clone is a deep copy.
func (d Daemon) Clone() Daemon {
	d.Runs = slices.Clone(d.Runs)
	return d
}

// Run returns the run with id, or nil.
func (d *Daemon) Run(id string) *Run {
	for i := range d.Runs {
		if d.Runs[i].ID == id {
			return &d.Runs[i]
		}
	}
	return nil
}

// Admitting is whether a spawn may be published (6.5).
func (d *Daemon) Admitting() bool { return d.Mode == Serving }

// MayPublish is the check of step d2, made under the admission lock.
func (d *Daemon) MayPublish(id string) bool {
	r := d.Run(id)
	return d.Admitting() && r != nil && r.Kind == Reserved
}

// Timers lists the timers armed now, as the events they deliver. A wait's
// timers carry its number, so each entry is a new value per wait: the
// shell arms a new entry once and cancels nothing, and Step drops a timer
// it does not list.
func (d *Daemon) Timers() []Event {
	var out []Event
	for i := range d.Runs {
		out = d.Runs[i].timers(out)
	}
	return out
}

func (r *Run) timers(out []Event) []Event {
	t := r.try()
	if r.Kind == Launched {
		out = append(out, StartTimeout{r.lane()})
	}
	switch r.Session.(type) {
	case Idle:
		switch r.Kind {
		case Launched:
			out = append(out, Redial{t})
		case Watched:
			out = append(out, Backoff{t})
		default: // no other run waits on a timer while idle
		}
	case Greeting:
		if r.Kind != Launched { // d4 waits for its own timeout
			out = append(out, Deadline{t})
		}
	case Proven:
		if r.Sig.Sig != 0 { // the ack's wait
			out = append(out, Deadline{t})
		}
	}
	if r.Kind == Ended && r.T == T3Retry {
		out = append(out, Retry{t})
	}
	return out
}

// stale is the one guard of a run's events: a result or timer of a wait
// the run has left, a frame of a connection it no longer holds, a timer
// not armed now, or a spawn job event once the job has moved on.
func (r *Run) stale(ev Event) bool {
	if t, ok := ev.(interface{ op() uint32 }); ok && t.op() != r.Op {
		return true
	}
	if c, ok := ev.(interface{ conn() uint64 }); ok && c.conn() != r.Conn() {
		return true
	}
	if _, ok := ev.(interface{ timer() }); ok {
		return !slices.Contains(r.timers(nil), ev)
	}
	if _, ok := ev.(ChildExited); ok {
		return r.Kind != Launched
	}
	return false
}

// Step applies one event.
func (d *Daemon) Step(ev Event) []Effect {
	var out []Effect
	switch e := ev.(type) {
	case Inventoried:
		out = d.inventoried(e, out)
	case Spawn:
		out = d.spawn(e, out)
	case CloseAdmission:
		d.closeAdmission(e)
	default:
		out = d.runEvent(ev, out)
	}
	return out
}

func (d *Daemon) inventoried(e Inventoried, out []Effect) []Effect {
	for _, f := range e.Found {
		d.Runs = append(d.Runs, Run{ID: f.ID, Server: f.Server, Port: f.Port, Record: f.Record, Unknown: !f.SpecOK, Kind: Watched, Session: Idle{}})
	}
	slices.SortFunc(d.Runs, func(a, b Run) int { return strings.Compare(a.ID, b.ID) })
	for i := range d.Runs {
		r := &d.Runs[i]
		why := WhyPending
		if r.Unknown {
			why = WhyUnreadable // the inventory verdict, before any probe
		}
		out = append(out, Recorded{Lane: r.lane(), Server: r.Server, Port: r.Port, Record: r.Record, Why: why})
		out = d.probe(r, out)
	}
	return out
}

// spawn is d0's part in the run view: reserve the name and port, which
// no run may hold (section 2.3), and stage the directory. Port 0 is no
// port: portless servers share it.
func (d *Daemon) spawn(e Spawn, out []Effect) []Effect {
	taken := slices.ContainsFunc(d.Runs, func(r Run) bool { return r.Server == e.Server || e.Port != 0 && r.Port == e.Port })
	if !d.Admitting() || taken {
		return append(out, SpawnFailed{e.Lane, SpawnRefused}, Released{e.Lane})
	}
	d.Runs = append(d.Runs, Run{ID: e.Run, Server: e.Server, Port: e.Port, Record: e.Record, Kind: Reserved, Session: Idle{}})
	slices.SortFunc(d.Runs, func(a, b Run) int { return strings.Compare(a.ID, b.ID) })
	return append(out, StageDir(e))
}

// closeAdmission is a detach or a stop-all; the first one asked holds.
// d2 publishes nothing from then on.
func (d *Daemon) closeAdmission(e CloseAdmission) {
	switch {
	case d.Mode != Serving:
	case e.All:
		d.Mode = StopAll
	default:
		d.Mode = Detaching
	}
}

// probe starts a classify attempt for r (section 6.2), ending its session.
func (d *Daemon) probe(r *Run, out []Effect) []Effect {
	if c := r.Conn(); c != 0 {
		out = append(out, CloseConn{r.lane(), c})
	}
	if r.Held() {
		r.Why = WhyPending
		out = append(out, Recorded{Lane: r.lane(), Server: r.Server, Port: r.Port, Record: r.Record, Why: WhyPending})
	}
	if r.Kind == Launched {
		r.Kind = Resolving
	}
	r.enter(Probing{})
	return append(out, ProbeRun{r.try()})
}

func (d *Daemon) dial(r *Run, in Inputs, out []Effect) []Effect {
	r.enter(Dialing{in})
	return append(out, Dial{r.try()})
}

// verdict classifies r from the probe's inputs and the session's result,
// and reports it. A run of a spawn job reports the job's result first
// (section 6.1, the result of d4).
func (d *Daemon) verdict(r *Run, in Inputs, s Hello, out []Effect) []Effect {
	in.Session = s
	res := Classify(in)
	if r.Unknown {
		res = Result{Verdict: VRecorded, Why: WhyUnreadable}
	}
	l, conn := r.lane(), r.Conn()
	job := r.Kind == Launched || r.Kind == Resolving
	if res.Verdict == VHeld {
		r.Kind = Watched
		r.enter(Proven{Conn: conn})
		if in.Ready { // a probe may predate this process's own F2
			r.Ready = Ready
		}
		out = append(out, d.held(r))
		return d.sendSignal(r, out)
	}
	if conn != 0 {
		out = append(out, CloseConn{l, conn})
	}
	switch {
	case !job:
	case res.Verdict == VEnded && res.End == NeverRan:
		out = append(out, SpawnFailed{l, SpawnNeverRan})
	default:
		out = append(out, SpawnUnresolved{l})
	}
	switch res.Verdict {
	case VRecorded:
		r.Kind, r.Why = Watched, res.Why
		r.enter(Idle{})
		return append(out, Recorded{Lane: l, Server: r.Server, Port: r.Port, Record: r.Record, Why: res.Why})
	case VSettled:
		return d.release(r, true, out)
	default: // VEnded; VHeld returned above
	}
	// A stop is the shim's record of an executed signal (end.json, or for
	// a lost run a proven status or ack), never what this daemon tried.
	ev := Evidence{End: res.End, Code: res.Code, Known: res.Known, Stopped: res.Stopped}
	if res.End == ExitedRun {
		ev.UptimeMs, ev.At = in.EndUptimeMs, in.EndAt
	}
	if res.End == Lost {
		ev.Stopped = r.Snap.LastSig > 0 || r.Acked > 0
		if r.Snap.HasExit {
			ev.Code, ev.Known = r.Snap.Exit.Code, true
		}
	}
	r.Kind, r.Exit, r.Sig = Ended, ev, SigReq{}
	r.settleAt(T1)
	return append(out, ReadLog{l})
}

func (d *Daemon) held(r *Run) Held {
	return Held{Lane: r.lane(), Ready: r.Ready == Ready, Status: r.Snap}
}

// release drops r: it holds no name or port from now on. A settled
// run's directory is removed, best effort.
func (d *Daemon) release(r *Run, settled bool, out []Effect) []Effect {
	l := r.lane()
	d.Runs = slices.DeleteFunc(d.Runs, func(x Run) bool { return x.ID == l.Run })
	out = append(out, Released{l})
	if settled {
		out = append(out, Remove{l})
	}
	return out
}

func (d *Daemon) runEvent(ev Event, out []Effect) []Effect {
	r := d.Run(RunOf(ev))
	if r == nil {
		return out
	}
	if r.stale(ev) {
		// A connection a left wait brings is closed unread.
		if e, ok := ev.(Dialed); ok && e.Conn != 0 {
			out = append(out, CloseConn{r.lane(), e.Conn})
		}
		return out
	}
	l := r.lane()
	switch e := ev.(type) {
	case Cancel:
		if r.Kind == Reserved {
			r.Kind = Cancelled
		}
	case Withdraw:
		// The core no longer wants the request: a later one is numbered
		// above it, and its ack, should it come, is dropped.
		if r.Sig.Sig != 0 {
			r.Floor = max(r.Floor, r.Sig.N)
			r.Withdrawn = r.Sig
			r.Sig = SigReq{}
			if p, ok := r.Session.(Proven); ok {
				r.enter(p) // the ack's wait ends
			}
		}
	case Signal:
		// The core sends one at a time and only to a run it holds.
		if r.Kind == Watched && r.Sig.Sig == 0 {
			r.Sig = SigReq{Sig: e.Sig}
			out = d.sendSignal(r, out)
		}
	case Staged:
		if !e.OK {
			out = append(out, SpawnFailed{l, SpawnFailedStage})
			return d.release(r, false, out)
		}
		out = append(out, Publish{l})
	case PublishDone:
		switch e.Outcome {
		case PublishedOK:
			r.Kind = Published
			return append(out, Launch{l})
		case PublishFailed:
			out = append(out, SpawnFailed{l, SpawnFailedRename})
		case PublishCancelled:
			out = append(out, SpawnFailed{l, SpawnCancelled})
		}
		return d.release(r, false, out)
	case ShimForked:
		if !e.OK { // classify reads the free lock and answers the job
			r.Kind = Resolving
			return d.probe(r, out)
		}
		r.Kind = Launched
		out = d.dial(r, Inputs{Lock: LockHeld, FilesOK: true, Child: true}, out)
	case Redial:
		out = d.dial(r, Inputs{Lock: LockHeld, FilesOK: true, Child: true}, out)
	case ChildExited, StartTimeout, Backoff:
		out = d.probe(r, out)
	case ReadyMatched:
		if r.Held() && r.Ready == NotReady {
			r.Ready = Creating
			out = append(out, CreateReady{l})
		}
	case ReadyCreated:
		if e.OK { // this process created F2: it alone fires on_recover
			r.Ready = Ready
			out = append(out, FireRecover{l})
			if r.Held() {
				out = append(out, d.held(r))
			}
			return out
		}
		if r.Ready == Creating {
			r.Ready = NotReady
		}
	case LogRead, ExitApplied, SettledCreated, Retry, Fired:
		return d.settle(r, ev, out)
	default:
		return d.session(r, ev, out)
	}
	return out
}

// session handles a wait's results, the frames of the run's connection
// and its deadline (section 3.5). The guard in runEvent has dropped what
// belongs to another wait or connection.
func (d *Daemon) session(r *Run, ev Event, out []Effect) []Effect {
	switch e := ev.(type) {
	case Probed:
		if e.Inputs.Lock == LockHeld && e.Inputs.FilesOK && !r.Unknown {
			return d.dial(r, e.Inputs, out)
		}
		return d.verdict(r, e.Inputs, SessionNone, out)
	case Dialed:
		s, _ := r.Session.(Dialing)
		switch {
		case e.Conn != 0:
			r.enter(Greeting{Conn: e.Conn, In: s.In})
		case r.Kind == Launched:
			r.enter(Idle{}) // the dial loop waits for Redial
		default:
			return d.verdict(r, s.In, SessionSilent, out)
		}
	case StatusFrame:
		bad := SessionNone
		switch {
		case e.Status.Proto != core.Proto:
			bad = SessionOtherLevel
		case e.Status.ID != r.ID:
			bad = SessionSilent
		}
		return d.status(r, e.Status, bad, out)
	case ErrorFrame:
		if e.Version {
			return d.status(r, core.Status{}, SessionOtherLevel, out)
		}
		return d.status(r, core.Status{}, SessionSilent, out)
	case AckFrame:
		p, ok := r.Session.(Proven)
		if !ok || r.Sig.Sig == 0 || e.N != r.Sig.N {
			return out
		}
		if e.Result == core.Delivered || e.Result == core.Empty {
			r.Acked = max(r.Acked, e.N)
		}
		r.Sig = SigReq{}
		r.enter(p) // the ack's wait ends
		return append(out, Signalled{r.lane(), e.Result})
	case EOF, Deadline:
		// The connection ended, or a reply is late. In d4 a hello that
		// ends unanswered is no answer: the dial loop redials until the
		// start timeout. Elsewhere an unanswered hello is a silent
		// session; any other end classifies again.
		g, greeting := r.Session.(Greeting)
		switch {
		case greeting && r.Kind == Launched:
			r.enter(Idle{})
			return append(out, CloseConn{r.lane(), g.Conn})
		case greeting:
			return d.verdict(r, g.In, SessionSilent, out)
		}
		return d.probe(r, out)
	}
	return out
}

// status is the one check of every reply to a hello and every later push:
// bad is SessionNone for a status of this run and level, else what it
// shows. A push that fails it ends the session, and classify runs again.
func (d *Daemon) status(r *Run, st core.Status, bad Hello, out []Effect) []Effect {
	switch s := r.Session.(type) {
	case Greeting:
		if bad != SessionNone {
			return d.verdict(r, s.In, bad, out)
		}
		r.Snap = st
		return d.verdict(r, s.In, SessionProven, out)
	case Proven:
		if bad != SessionNone {
			return d.probe(r, out)
		}
		r.Snap = st
		return append(out, d.held(r))
	}
	return out
}

// sendSignal sends the core's request on a proven session: a new one
// numbered after the last executed, or again one whose ack was lost and
// that the session's status shows not executed (section 4.2). The ack's
// wait begins.
func (d *Daemon) sendSignal(r *Run, out []Effect) []Effect {
	p, ok := r.Session.(Proven)
	if !ok || r.Sig.Sig == 0 {
		return out
	}
	if r.Sig.N != 0 && r.Snap.LastSig >= r.Sig.N {
		r.Sig = SigReq{}
		return append(out, Signalled{r.lane(), core.Delivered})
	}
	if r.Sig.N == 0 {
		executed := max(r.Snap.LastSig, r.Acked)
		r.Sig.N = max(executed+1, r.Floor+1)
		if w := r.Withdrawn; w.Sig == r.Sig.Sig && w.N > executed {
			r.Sig.N = w.N
		}
	}
	r.enter(p)
	return append(out, SendSignal{Lane: r.lane(), Conn: p.Conn, N: r.Sig.N, Sig: r.Sig.Sig})
}

// settle carries an ended run through T1 to T4 (section 6.3). F4 is the
// release: T3 waits for the core's ExitApplied, T4 fires the effects in
// the process that created F4, and the run is then released and removed.
func (d *Daemon) settle(r *Run, ev Event, out []Effect) []Effect {
	l := r.lane()
	switch e := ev.(type) {
	case LogRead:
		if r.Kind == Ended && r.T == T1 {
			r.settleAt(T2)
			out = append(out, RunEnded{l, r.Exit})
		}
	case ExitApplied:
		if r.Kind == Ended && r.T == T2 {
			r.Crash = e.Crash
			r.settleAt(T3)
			out = append(out, CreateSettled{l})
		}
	case SettledCreated:
		if !e.OK {
			r.settleAt(T3Retry)
			break
		}
		r.Kind = Settled
		out = append(out, FireEffects{Lane: l, Server: r.Server, Crash: r.Crash})
	case Retry:
		if r.Kind == Ended && r.T == T3Retry {
			r.settleAt(T3)
			out = append(out, CreateSettled{l})
		}
	case Fired:
		out = d.release(r, true, out)
	}
	return out
}
