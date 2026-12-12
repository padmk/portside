package loop

import (
	"maps"
	"slices"
	"strconv"

	"github.com/padmk/portside/internal/shim/core"
	"github.com/padmk/portside/internal/supervisor/runview"
)

// start is a Start request: a schedule's start skips a server that is
// active or in a transition; any other is answered busy while the daemon
// shuts down or the server stops, restarts or is renamed (the guard), and
// otherwise asks for a start, joining one under way.
func (s *State) start(e Start, req Seq) {
	sv := s.current(e.Name)
	switch {
	// The record the caller decided for must be the one the name resolves to
	// now; a caller that saw no record (e.Record "") is refused once one exists.
	case sv != nil && sv.ID != e.Record, sv == nil && e.Record != "":
		s.replaced(e.Waiter, e.Trigger == TriggerSchedule, "start", e.Name)
		return
	case sv == nil:
		s.reply(e.Waiter, Outcome{Kind: Unknown, Err: "unknown server " + strconv.Quote(e.Name)})
		return
	case e.Trigger == TriggerSchedule && (!s.serving() || s.active(sv) || s.transition(sv) != steady):
		s.reply(e.Waiter, Outcome{Kind: OK})
		return
	}
	// The guard comes before any intent or waiter changes.
	if k := s.transition(sv); !s.serving() || k == inStop || k == inRestart {
		s.busy(e.Waiter)
		return
	}
	trigger := e.Trigger
	if trigger == 0 {
		trigger = TriggerStart
	}
	if req == 0 {
		req = s.next()
	}
	s.request(sv, req, trigger)
	user := trigger != TriggerSchedule
	if a := sv.Start; a != nil {
		// Joining a start under way, the request raises its stop
		// finality: a Stop asked before it does not fail it. Task
		// freshness keeps the start's own request time (Req).
		a.Asked = max(a.Asked, req)
		a.Explicit = a.Explicit || user
	}
	if e.Waiter != 0 {
		sv.asked, sv.explicit = req, user
	}
	switch {
	case e.Waiter == 0:
	case e.UntilReady:
		// Bound to the start under way, which binds it to its spawn, else
		// to the run that serves the request.
		w := ReadyWaiter{ID: e.Waiter}
		if sv.Start == nil {
			w.Run = sv.Run
		}
		sv.ReadyWaiters = append(sv.ReadyWaiters, w)
	default:
		sv.StartWaiters = append(sv.StartWaiters, e.Waiter)
	}
}

// startTogether gives every target one request time before settling any
// of their attempts, so they can share the success of a prerequisite task.
func (s *State) startTogether(e StartTogether) {
	if len(e.Targets) == 0 {
		return
	}
	req := s.next()
	for _, t := range e.Targets {
		s.start(Start{Name: t.Name, Record: t.Record, Waiter: t.Waiter, UntilReady: t.UntilReady}, req)
	}
}

// stop is a Stop request: the intent ends, a start under way is
// withdrawn, a restart due is dropped, and the run stops. With Run it
// applies only while that run is the server's live one; with Dismiss a
// temporary copy is removed.
func (s *State) stop(e Stop) {
	if e.Record == "" {
		// The caller's snapshot had no record for the name: it is refused,
		// not applied to whatever record the name resolves to now.
		s.reply(e.Waiter, Outcome{Kind: Unknown, Err: "unknown server " + strconv.Quote(e.Name)})
		return
	}
	sv := s.stopTarget(e.Name, e.Record)
	r := (*Run)(nil)
	if sv != nil {
		r = s.runs[sv.Run]
	}
	switch {
	case sv == nil:
		s.replaced(e.Waiter, false, "stop", e.Name)
		return
	case s.sealedOrClosing():
		// Nothing can be signalled any more: the caller retries into the
		// next daemon.
		s.busy(e.Waiter)
		return
	case e.Run != "" && (r == nil || r.ID != e.Run || r.Phase != Live):
		s.reply(e.Waiter, Outcome{Kind: RunChanged, Err: ErrRunChanged})
		return
	}
	sv.Wanted, sv.Restart, sv.Retries, sv.auto = false, nil, 0, false
	sv.Stopped = s.next()
	if r == nil && sv.Status != Stopped {
		sv.Status, sv.Note, sv.Settled, sv.SettledAt = Stopped, "", sv.Stopped, s.now
	}
	sv.Start = nil
	s.answerAll(sv, Outcome{Kind: Withdrawn, Err: ErrStoppedNotReady})
	if e.Waiter != 0 {
		sv.StopWaiters = append(sv.StopWaiters, e.Waiter)
	}
	if r != nil {
		// A restart's stop becomes this Stop: no start follows it. Another
		// run of the record (one the inventory found next to it) stops too.
		r.Restart = false
		s.stopRun(r)
		for _, x := range s.blockers(sv) {
			if x != r && x.sv == sv && (x.Stop == nil || x.Stop.Expired) {
				x.Restart = false
				s.stopRun(x)
			}
		}
	} else {
		// A dropped namesake's run is waited for under this Stop's
		// deadline.
		for _, b := range s.blockers(sv) {
			if b.Stop == nil || b.Stop.Expired {
				s.stopRun(b)
			}
		}
	}
	if e.Dismiss && sv.Origin != "" {
		sv.dismiss = true
		s.dismissed(sv)
	}
}

// stopTarget is the record a Stop applies to: the record it names, also a
// removed one that still holds a run, and no other, so a replacement of the
// name is never stopped in its place.
func (s *State) stopTarget(name string, rec RecordID) *Server {
	for _, sv := range s.servers {
		if sv.ID == rec && sv.Def.Name == name && (!sv.Dropped || sv.Run != "") {
			return sv
		}
	}
	return nil
}

// dismissed drops a copy marked for dismissal once no run of it is
// left; until then it stays addressable, so a Stop that did not stop it
// can be asked again.
func (s *State) dismissed(sv *Server) {
	if !sv.dismiss || sv.Dropped || slices.ContainsFunc(s.runIDs(), func(id RunID) bool { return s.runs[id].sv == sv }) {
		return
	}
	s.drop(sv)
}

// ErrRunChanged is the error of a Stop whose run is no longer the
// server's live one.
const ErrRunChanged = "the server's run changed"

// stopRun stops r in whatever phase it is: a starting run publishes
// nothing (or stops once held), a live one begins its ladder, an ended
// one is waited for. Each gets the generation's deadline.
func (s *State) stopRun(r *Run) {
	switch r.Phase {
	case Spawning:
		s.feed(runview.Cancel{Lane: runview.Lane{Run: r.ID}})
		s.armStop(r)
	case Live:
		s.beginStop(r)
	case Ended, Applied:
		s.armStop(r)
	}
}

// report handles one of the run view's reports.
func (s *State) report(rep runview.Report) {
	switch x := rep.(type) {
	case runview.Held:
		s.held(x)
	case runview.Recorded:
		s.recorded(x)
	case runview.SpawnFailed:
		s.spawnFailed(x)
	case runview.SpawnUnresolved:
		// Its starts are answered by its proof (answer), its end
		// (answerFirstFailure) or their caller's deadline.
		if r := s.runs[x.Run]; r != nil && r.Phase == Spawning {
			r.Phase = Live
		}
	case runview.Signalled:
		s.signalled(x)
	case runview.RunEnded:
		s.ended(x)
	case runview.Released:
		s.released(x.Run)
	}
}

func (s *State) answerStarts(r *Run, o Outcome) {
	if sv := r.sv; sv.Run == r.ID && sv.Start == nil {
		s.answerAll(sv, o)
	}
}

// held is R1 and R2: a run with a proven session runs for its server
// while the server wants it; any other is stopped. A run of the server
// held while the server's run is another one that is not live (a run the
// inventory introduced first) takes the server's name.
func (s *State) held(x runview.Held) {
	r := s.runs[x.Run]
	if r == nil {
		return
	}
	r.Held, r.Snap = true, x.Status
	r.seen = r.seen || x.Status.Phase == core.Running
	r.Ready = r.Ready || x.Ready
	if r.Phase == Spawning {
		r.Phase = Live
	}
	if r.Phase != Live {
		return
	}
	_, firstProof := r.launch.(proving)
	s.transitionLaunch(r, lProven{})
	sv := r.sv
	if sv.Run != r.ID {
		if cur := s.runs[sv.Run]; cur == nil || cur.Phase != Live || !cur.Held {
			sv.Run = r.ID
		}
	}
	if a := sv.Start; a != nil && a.Barrier == nil && sv.Run == r.ID && s.serves(sv) {
		// A start asked while the record's run was another one that did
		// not serve it (one that ended, found next to this one by the
		// inventory) is served by this run instead of stopping it.
		sv.Start = nil
		bindReady(sv, r.ID)
	}
	if sv.Run == r.ID && r.Stop == nil && x.Status.Phase == core.Running {
		sv.Status = Running
	}
	// A fork proven after its stop was answered gets a ladder of its own,
	// so its shim ends; a session proven again keeps its expired stop, and
	// only a new Stop signals it.
	if s.mustStop(r) && (r.Stop == nil || firstProof && r.Stop.Expired) {
		s.transitionLaunch(r, lReap{})
		s.beginStop(r)
		return
	}
	s.nextRung(r)
}

// attach is the record an inventory run belongs to, nil when it belongs to
// none. A run attaches only by the record id its spec names.
func (s *State) attach(x runview.Recorded) *Server {
	if sv := s.byID(RecordID(x.Record)); sv != nil && sv.Def.Name == x.Server {
		return sv
	}
	return nil
}

// recorded applies an inventory run's verdict. A run that cannot be
// attached is a dropped record of its own. A verdict that is not pending
// (a helper that did not answer within the reply wait, of another level,
// or with an unreadable spec) answers the starts waiting for the run busy:
// the run view probes it again, and they may retry.
func (s *State) recorded(x runview.Recorded) {
	r := s.runs[x.Run]
	if r == nil {
		r = s.introduce(x)
	}
	r.Held = false
	if x.Why != runview.WhyPending {
		s.answerStarts(r, Outcome{Kind: Busy, Err: ErrBusy})
	}
}

// introduce makes the inventory run x the run of its record: the record it
// attaches to, else a dropped record of its own.
func (s *State) introduce(x runview.Recorded) *Run {
	sv := s.attach(x)
	if sv == nil {
		sv = &Server{ID: s.orphanID(x), Def: ServerDef{Name: x.Server, Port: x.Port}, Dropped: true, Status: Stopped}
		s.servers = append(s.servers, sv)
	}
	r := &Run{ID: x.Run, Server: x.Server, Record: sv.ID, sv: sv, Def: sv.Def, Phase: Live}
	r.Def.Port = x.Port
	s.runs[x.Run] = r
	if sv.Run == "" {
		sv.Run = x.Run
	}
	return r
}

// orphanID is the record id of the dropped record of run x: the id its
// spec names, or a fresh one when its spec cannot be read, so it shares
// none with a configured record.
func (s *State) orphanID(x runview.Recorded) RecordID {
	if x.Why == runview.WhyUnreadable {
		return s.mintRecord()
	}
	return RecordID(x.Record)
}

// spawnFailed is the spawn job's answer that the start failed. Before d2
// nothing was published and the release follows; a run that never ran
// was published and is settled like any other.
func (s *State) spawnFailed(x runview.SpawnFailed) {
	r := s.runs[x.Run]
	if r == nil || r.Phase != Spawning {
		return
	}
	sv := r.sv
	switch {
	case x.Why == runview.SpawnCancelled && sv.Wanted && s.serving():
		// A Restart asked for a fresh run after the Stop that cancelled
		// the run: it spawns once the run is released.
	case x.Why == runview.SpawnCancelled && !s.serving():
		s.answerStarts(r, Outcome{Kind: Busy, Err: ErrBusy})
	case x.Why == runview.SpawnCancelled:
		s.answerStarts(r, Outcome{Kind: Withdrawn, Err: ErrStoppedNotReady})
	default:
		text, status, kind := spawnText(x.Why), Crashed, Failed
		if f := r.Fail; f != nil && x.Why == runview.SpawnFailedStage {
			text = f.Text
			if f.PortBusy {
				status, kind = Blocked, PortBusy
			}
		}
		r.failure = Outcome{Kind: kind, Err: text}
		if sv.Run == r.ID && !r.Restart && sv.Start == nil {
			sv.Status, sv.Note = status, text
			s.markSettled(sv, s.now)
			sv.Fail, sv.FailErr = sv.Settled, text
			sv.Wanted, sv.Start = false, nil
			s.answerAll(sv, Outcome{Kind: kind, Err: text})
			name := sv.Def.Name
			s.emit(func(id EffectID) Effect { return StartFailed{ID: id, Server: name, Err: text} })
		}
	}
	if x.Why == runview.SpawnNeverRan {
		r.Phase = Live
	}
}

func spawnText(why runview.SpawnWhy) string {
	switch why {
	case runview.SpawnRefused:
		return "the name or port is held by another run"
	case runview.SpawnFailedRename:
		return "could not publish the run directory"
	case runview.SpawnNeverRan:
		return "the server never ran"
	default:
		return "could not stage the run directory"
	}
}

// released drops a run the run view released: the next run of its
// record takes its name, and a dropped record with no run left goes.
func (s *State) released(id RunID) {
	r := s.runs[id]
	if r == nil {
		return
	}
	// The ready waiters bound to the run get its verdict while its facts
	// are still here.
	s.answerReady(r.sv)
	delete(s.runs, id)
	sv := r.sv
	defer s.dismissed(sv)
	if sv.Run != id {
		return
	}
	sv.Run = ""
	for _, other := range s.runIDs() {
		if s.runs[other].sv == sv {
			sv.Run = other
			break
		}
	}
	if sv.Run == "" && (sv.Status == Starting || sv.Status == Running || sv.Status == Stopping) {
		sv.Status = Stopped
	}
}

// runIDs are the runs' ids in order.
func (s *State) runIDs() []RunID { return slices.Sorted(maps.Keys(s.runs)) }

// beginStop starts a stop generation of a live run, or joins the one
// under way. A request an earlier generation left in the run view is
// withdrawn first; the new one is numbered above it.
func (s *State) beginStop(r *Run) {
	if r.Stop != nil && !r.Stop.Expired {
		return
	}
	s.feed(runview.Withdraw{Lane: runview.Lane{Run: r.ID}})
	s.armStop(r)
	if sv := r.sv; sv.Run == r.ID {
		sv.Status = Stopping
	}
	s.nextRung(r)
}

// armStop starts a stop generation with its absolute deadline and no
// rung asked yet, unless one stands. An ended run's generation sends
// nothing (nextRung and the fence look at the phase); its deadline only
// answers the Stop.
func (s *State) armStop(r *Run) {
	if r.Stop != nil && !r.Stop.Expired {
		return
	}
	s.nextGen++
	st := &StopLadder{Gen: s.nextGen}
	st.Deadline = s.arm(s.ladder(r), timer{kind: tStopDeadline, run: r.ID, gen: st.Gen})
	r.Stop = st
}

// nextRung asks for the next signal of the ladder when nothing is out:
// after the rung asked last, or for the first rung after both the last
// signal the shim executed (Status.LastKind) and the last one this
// daemon wrote, so no rung is sent twice, also across daemons. A run whose session is not proven gets it on reproof.
func (s *State) nextRung(r *Run) {
	st := r.Stop
	if st == nil || st.Expired || st.Out || st.Grace != 0 || r.Phase != Live || s.sealedOrClosing() {
		return
	}
	// The first rung of a generation is chosen only on a proven
	// session, whose status is current.
	v := s.rv.Run(r.ID)
	if v == nil || v.Kind != runview.Watched || !v.Held() {
		return
	}
	// A generation's first rung follows the last signal the shim executed
	// or confirmed. A SIGKILL handed out but never confirmed does not count:
	// the run may still live, so the ladder asks for it again.
	last := st.Sig
	if last == 0 {
		last = max(r.Snap.LastKind, r.Confirmed, min(r.Written, core.SigTerm))
	}
	var next core.Sig
	switch last {
	case 0:
		next = core.SigInt
	case core.SigInt:
		next = core.SigTerm
	case core.SigTerm:
		next = core.SigKill
	default:
		return // the ladder is spent; the deadline answers
	}
	st.Sig, st.Out = next, true
	s.feed(runview.Signal{Lane: runview.Lane{Run: r.ID}, Sig: next})
}

// signalled completes the outstanding rung. An ack of a rung no stop
// waits for (a withdrawn or superseded one) changes nothing.
func (s *State) signalled(x runview.Signalled) {
	r := s.runs[x.Run]
	if r == nil || r.Stop == nil || !r.Stop.Out {
		return
	}
	st := r.Stop
	st.Out = false
	if x.Result != core.Delivered && x.Result != core.Empty {
		s.nextRung(r)
		return
	}
	r.Confirmed = max(r.Confirmed, st.Sig)
	var wait Duration
	switch st.Sig {
	case core.SigInt:
		wait = s.grace(r)
	case core.SigTerm:
		wait = TermWait
	case core.SigKill:
		wait = KillWait
	}
	st.Grace = s.arm(wait, timer{kind: tGrace, run: r.ID, gen: st.Gen})
}

// stopExpired is a stop generation's deadline: its waiters get
// NotStopped, nothing more is sent, and the run keeps its reservation.
func (s *State) stopExpired(r *Run) {
	r.Stop.Expired, r.Stop.Out = true, false
	for _, sv := range s.servers {
		// The record's own Stop, or the Stop of another record of the
		// name (a new one, or one dropped too) that has no run of its own
		// and waits for this one.
		if sv.Def.Name != r.Server || sv.Run != r.ID && (sv == r.sv || sv.Run != "") {
			continue
		}
		for _, w := range sv.StopWaiters {
			s.reply(w, notStopped)
		}
		sv.StopWaiters = nil
	}
}

// notStopped answers a Stop whose deadline came while a run of its name
// was still there.
var notStopped = Outcome{Kind: NotStopped, Err: ErrNotStopped}

// ended is T2. The first end of a run applies its exit once: history,
// retry decision and status, with its ledger key, all in the next save.
// A key already certified is replayed at once with no hook; one that
// waits for its save waits.
func (s *State) ended(x runview.RunEnded) {
	r := s.runs[x.Run]
	if r == nil {
		return
	}
	if r.Stop != nil {
		// Nothing more is sent; the generation's deadline still answers
		// its Stop if the release does not come first.
		r.Stop.Out = false
	}
	if r.Phase == Ended || r.Phase == Applied {
		return
	}
	r.Phase, r.Exit, r.Held = Ended, x.Exit, false
	r.sv.LastExit = exitFact(x.Exit)
	switch x.Exit.End {
	case runview.NeverRan:
		s.exitApplied(r, false)
		return
	case runview.Rebooted:
		s.rebooted(r)
		return
	case runview.ExitedRun, runview.Lost: // applied below
	}
	if rev, ok := s.ledger[r.ID]; ok {
		if rev <= s.save.committedRev {
			s.exitApplied(r, false)
		}
		return
	}
	s.ledger[r.ID] = unsaved
	s.applyExit(r)
}

// rebooted is the end of a run the computer's restart ended: it is no
// failure, so history, the retry budget and the intent stay; resume
// decides as at the start whether the server comes back once the run is
// released.
func (s *State) rebooted(r *Run) {
	if sv := r.sv; sv.Run == r.ID {
		sv.Status, sv.Note = Stopped, NoteRebooted
		s.markSettled(sv, s.endedAt(r.Exit))
	}
	s.exitApplied(r, false)
}

// unwant ends the server's intent after its start failed or its run
// ended with no restart due; the starts waiting for it fail.
func (s *State) unwant(sv *Server, why string) {
	sv.Wanted, sv.Start = false, nil
	s.answerAll(sv, Outcome{Kind: Failed, Err: why})
}

// exitApplied is the end of T2: the run view creates the settled file.
// After the final save is out the next daemon does it.
func (s *State) exitApplied(r *Run, crash bool) {
	if s.shut != nil && s.shut.Stage != draining {
		return
	}
	r.Phase = Applied
	s.feed(runview.ExitApplied{Lane: runview.Lane{Run: r.ID}, Crash: crash})
}
