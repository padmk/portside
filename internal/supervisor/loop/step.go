package loop

import (
	"github.com/padmk/portside/internal/shim/core"
	"github.com/padmk/portside/internal/supervisor/runview"
)

// Step applies one event and returns the effects to carry out and the
// replies to send.
func (s *State) Step(in Envelope) Out {
	s.now = in.At
	ev := in.Ev
	if s.closed {
		closed := Outcome{Kind: Refused, Err: ErrClosed}
		if e, ok := ev.(StartTogether); ok {
			for _, t := range e.Targets {
				s.reply(t.Waiter, closed)
			}
		} else {
			s.reply(waiterOf(ev), closed)
		}
		return s.take()
	}
	switch e := ev.(type) {
	case Start:
		s.start(e, 0)
	case StartTogether:
		s.startTogether(e)
	case Stop:
		s.stop(e)
	case Restart:
		s.restart(e)
	case WatchRestart:
		s.watchRestart(e)
	case OverMemory:
		s.overMemory(e)
	case PortFree:
		if sv := s.current(e.Name); sv != nil && !s.active(sv) && sv.Status == Blocked {
			sv.Status, sv.Note = Stopped, ""
		}
	case Reload:
		s.reload(e)
	case ReadStatus:
		s.readStatus(e)
	case AddCopy:
		s.addCopy(e)
	case Readiness:
		s.readiness(e)
	case Shutdown:
		s.shutdown(e)
	case Close:
		s.close(e)
	case Abandon:
		s.abandon(e.Waiter)
	case RunResult:
		s.runResult(e)
	case Saved:
		s.saved(e)
	case Fired:
		s.fired(e)
	case Frame:
		if s.closing == nil && s.takesFrame(e.Ev) {
			s.feed(e.Ev)
		}
	case Retired:
		s.retiredResult(e)
	case HookCrashed:
		s.hookCrashed(e)
	case HookProblem:
		s.hookProblem(e)
	case HookRecovered:
		s.hookRecovered(e)
	case SetSchedule:
		s.setSchedule(e)
	case ScheduleRan:
		s.scheduleRan(e)
	}
	s.settle()
	return s.take()
}

// Errors of outcomes.
const (
	ErrShuttingDown = "the daemon is shutting down"
	ErrClosed       = "the daemon has stopped"
)

func waiterOf(ev Event) WaiterID {
	switch e := ev.(type) {
	case Start:
		return e.Waiter
	case Stop:
		return e.Waiter
	case Reload:
		return e.Waiter
	case ReadStatus:
		return e.Waiter
	case AddCopy:
		return e.Waiter
	case Shutdown:
		return e.Waiter
	case Close:
		return e.Waiter
	}
	return 0
}

func (s *State) take() Out {
	o := s.o
	s.o = Out{}
	return o
}

// settle runs the rules that derive work from the state until none
// applies, then answers, seals, saves and closes as the state allows.
func (s *State) settle() {
	for {
		s.drain()
		progress := s.advance()
		progress = s.writes() || progress
		if !progress && len(s.queue) == 0 {
			break
		}
	}
	s.answerUnresolved()
	s.forget()
	s.sealCheck()
	s.answer()
	s.saves()
	s.closeCheck()
	s.armRunView()
}

// emit hands an effect out under a new id.
func (s *State) emit(mk func(EffectID) Effect) EffectID {
	s.nextID++
	id := EffectID(s.nextID)
	e := mk(id)
	s.out[id] = e
	s.o.Effects = append(s.o.Effects, e)
	return id
}

func (s *State) arm(after Duration, t timer) EffectID {
	id := s.emit(func(id EffectID) Effect { return Arm{ID: id, After: after} })
	s.timers[id] = t
	return id
}

func (s *State) reply(w WaiterID, o Outcome) {
	if w != 0 {
		s.o.Replies = append(s.o.Replies, Reply{Waiter: w, Outcome: o})
	}
}

// feed queues an event for the run view.
func (s *State) feed(ev runview.Event) { s.queue = append(s.queue, ev) }

// drain steps the run view through the queue. Its reports are handled
// at once, in order; they may queue more events.
func (s *State) drain() {
	for len(s.queue) > 0 {
		ev := s.queue[0]
		s.queue = s.queue[1:]
		for _, e := range s.rv.Step(ev) {
			if r, ok := e.(runview.Report); ok {
				s.report(r)
				continue
			}
			s.runEffect(e)
		}
	}
}

// runEffect routes one of the run view's effects. Publish and Launch are
// decided by the run's launch reservation (launch.go); a signal's write is
// derived by writes; daemon-level effects belong to the start sequence,
// which ran before New.
func (s *State) runEffect(e runview.Effect) {
	switch x := e.(type) {
	case runview.Publish:
		s.publish(x.Run)
	case runview.Launch:
		s.launch(x.Run)
	case runview.StageDir:
		if s.closing == nil {
			s.stage(x.Run)
		}
	case runview.SendSignal:
	case runview.CloseConn:
		s.closeConn(x.Run, x.Conn)
	default:
		if s.closing != nil {
			return
		}
		s.emit(func(id EffectID) Effect { return RunEffect{ID: id, E: e} })
	}
}

// stage hands out the staging of run's directory with the launch the run
// was admitted with. A run is in s.runs from its spawn until its staging
// is the only thing left, so the launch is there.
func (s *State) stage(run RunID) {
	launch := s.runs[run].Launch
	s.emit(func(id EffectID) Effect { return Stage{ID: id, Run: run, Launch: launch} })
}

func (s *State) closeConn(run RunID, conn uint64) {
	delete(s.written, conn)
	s.emit(func(id EffectID) Effect { return CloseConn{ID: id, Run: run, Conn: conn} })
}

// publish is d2: the rename goes ahead only while the run view admits it
// and the loop still wants the run. Otherwise the staged directory is
// discarded, and the run view is told it was cut once the discard answers.
func (s *State) publish(run RunID) {
	r := s.runs[run]
	if s.launchWanted(r) && s.rv.MayPublish(run) {
		s.transitionLaunch(r, lEmitPublish{})
		s.emitRun(runview.Publish{Lane: runview.Lane{Run: run}})
		return
	}
	s.transitionLaunch(r, lCancelStaged{})
}

// launch is d3: the published run is forked.
func (s *State) launch(run RunID) { s.transitionLaunch(s.runs[run], lEmitLaunch{}) }

// discarded applies the answer of a staged directory's discard. A run the
// run view already released has no record left to tell.
func (s *State) discarded(run RunID) {
	if r := s.runs[run]; r != nil {
		s.transitionLaunch(r, lDiscarded{})
	}
}

// runResult applies the result of a run effect when it is the answer the
// effect expects (answer.go). Any other result leaves the effect
// outstanding. A resource the result hands over is disposed of here when
// its run has left the run view meanwhile.
func (s *State) runResult(e RunResult) {
	eff, ok := s.out[e.ID]
	if !ok || !answersRun(eff, e.Ev) {
		return
	}
	delete(s.out, e.ID)
	s.o.Accepted = e.ID
	switch x := eff.(type) {
	case WriteSignal:
		if s.writing[x.Conn] == e.ID {
			delete(s.writing, x.Conn)
		}
		return
	case Discard:
		s.discarded(x.Run)
		return
	case CloseConn, StartFailed:
		return
	}
	switch ev := e.Ev.(type) {
	case runview.Staged:
		// The run view releases a run only after its reservation answered
		// every effect, so a staging always finds its run still there.
		if r := s.runs[ev.Run]; !ev.OK && r != nil {
			r.Fail = e.Fail
		}
	case runview.PublishDone:
		// The reservation feeds the run view its publication outcome itself,
		// once the publication is decided.
		if r := s.runs[ev.Run]; r != nil {
			s.transitionLaunch(r, lPublished{outcome: ev.Outcome})
		}
		return
	case runview.ShimForked:
		if r := s.runs[ev.Run]; r != nil {
			s.transitionLaunch(r, lForked{})
		}
	case runview.Dialed:
		// A connection no run takes (closing, or the run is gone) is
		// closed here; the run view closes one its run left.
		if s.closing != nil || s.rv.Run(ev.Run) == nil {
			if ev.Conn != 0 {
				s.closeConn(ev.Run, ev.Conn)
			}
			return
		}
	}
	if e.Ev != nil {
		s.feed(e.Ev)
	}
}

// retiredResult applies a Retire's answer; only an outstanding Retire
// takes one.
func (s *State) retiredResult(e Retired) {
	eff, ok := s.out[e.ID].(Retire)
	if !ok {
		return
	}
	delete(s.out, e.ID)
	s.o.Accepted = e.ID
	if r := s.runs[eff.Run]; r != nil {
		s.transitionLaunch(r, lRetired{err: e.Err})
	}
}

// fired applies a timer, answered only by an outstanding Arm. A timer whose
// purpose is gone is dropped by the rule it belongs to.
func (s *State) fired(e Fired) {
	if _, ok := s.out[e.ID].(Arm); !ok {
		return
	}
	delete(s.out, e.ID)
	s.o.Accepted = e.ID
	t := s.timers[e.ID]
	delete(s.timers, e.ID)
	switch t.kind {
	case tRunView:
		delete(s.rvArmed, t.rv)
		if s.closing == nil {
			s.feed(t.rv)
		}
	case tBackoff:
		s.backoffFired(t.sv, e.ID)
	case tDependency:
		if a := t.sv.Start; a != nil && a.Deadline == e.ID {
			s.deadline(t.sv)
		}
	case tGrace:
		if r := s.runs[t.run]; r != nil && r.Stop != nil && r.Stop.Gen == t.gen && r.Stop.Grace == e.ID {
			r.Stop.Grace = 0
			s.nextRung(r)
		}
	case tStopDeadline:
		if r := s.runs[t.run]; r != nil && r.Stop != nil && r.Stop.Gen == t.gen {
			s.stopExpired(r)
		}
	case tShutdown:
		if s.shut != nil && s.shut.Stage == draining {
			s.seal()
		}
		if s.shut != nil {
			s.resolve(false, ErrDeadlineNoSave)
		}
	case tClose:
		if s.closing != nil {
			s.answerClose(true)
		}
	case tSaveRetry:
		if s.save.retry == e.ID {
			s.save.retry = 0
		}
	case tRetire:
		if r := s.runs[t.run]; r != nil {
			s.transitionLaunch(r, lBackoff{timer: e.ID})
		}
	}
}

// Durations of the run view's timers.
const (
	ReplyWait    = 2 * Second
	StartWait    = 5 * Second
	RedialWait   = 20 * Millisecond
	ProbeBackoff = Second
	SettleRetry  = Second
)

// armRunView arms each timer the run view lists that is not armed yet;
// a timer it no longer lists is dropped by the run view when it fires.
func (s *State) armRunView() {
	if s.closing != nil || s.closed {
		return
	}
	for _, t := range s.rv.Timers() {
		if s.rvArmed[t] {
			continue
		}
		s.rvArmed[t] = true
		after := ReplyWait
		switch t.(type) {
		case runview.StartTimeout:
			after = StartWait
		case runview.Redial:
			after = RedialWait
		case runview.Backoff:
			after = ProbeBackoff
		case runview.Retry:
			after = SettleRetry
		}
		s.arm(after, timer{kind: tRunView, rv: t})
	}
}

// writes hands each proven connection its next frame: the run view's
// signal request, once the previous write on that connection answered.
// The request must still be the current rung of a stop generation that
// has not expired, in a daemon that has not sealed; otherwise it is
// withdrawn and never written.
func (s *State) writes() bool {
	progress := false
	for i := range s.rv.Runs {
		v := &s.rv.Runs[i]
		p, ok := v.Session.(runview.Proven)
		if !ok || v.Sig.Sig == 0 || v.Sig.N == 0 || v.Sig.N <= s.written[p.Conn] || s.writing[p.Conn] != 0 {
			continue
		}
		r := s.runs[v.ID]
		if r == nil || !s.authorized(r, v.Sig.Sig) {
			s.feed(runview.Withdraw{Lane: runview.Lane{Run: v.ID}})
			progress = true
			continue
		}
		run, conn, sr := v.ID, p.Conn, v.Sig
		s.written[conn] = sr.N
		r.Written = max(r.Written, sr.Sig)
		s.writing[conn] = s.emit(func(id EffectID) Effect {
			return WriteSignal{ID: id, Run: run, Conn: conn, N: sr.N, Sig: sr.Sig}
		})
		progress = true
	}
	return progress
}

// authorized is the fence of a signal's write: the stop that asked for
// sig still stands.
func (s *State) authorized(r *Run, sig core.Sig) bool {
	st := r.Stop
	return st != nil && r.Phase == Live && !st.Expired && st.Out && st.Sig == sig && !s.sealedOrClosing()
}
