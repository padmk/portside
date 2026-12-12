package loop

import "slices"

// The guard: a request other than a Stop, on a server in a transition it
// cannot join or while the daemon shuts down, is answered Busy at once and
// changes nothing; a Stop is busy only after the shutdown sealed. A Start
// of a server that is starting joins that start; a Stop pre-empts every
// transition; a reload from the file watcher is never refused while the
// daemon serves.

// transitionKind is the transition a record is in.
type transitionKind uint8

const (
	steady transitionKind = iota
	// inStart: a start is under way or its run is spawning or starting.
	inStart
	// inBackoff: an automatic restart is due. A Start joins it by starting
	// now; a Restart is busy.
	inBackoff
	// inStop: the record is not wanted and a run of its name under a Stop
	// (not a restart's) is still spawning or live, or a Stop's answer is
	// still pending; or a run of a record a reload replaced, which the
	// record's start waits for, is still spawning or live. A run that ended
	// and waits only for its release is not a stop: a start waits for it.
	inStop
	// inRestart: a run of the record stops for a start that follows, or
	// the record's start waits behind a restart's barrier.
	inRestart
)

// transition is the transition sv is in, steady for none.
func (s *State) transition(sv *Server) transitionKind {
	r := s.runs[sv.Run]
	held := func(id RunID) bool {
		x := s.runs[id]
		return x != nil && (x.Phase == Spawning || x.Phase == Live)
	}
	switch {
	case sv.Start != nil && sv.Start.Barrier != nil && slices.ContainsFunc(sv.Start.Barrier.Runs, func(id RunID) bool { return s.runs[id] != nil }),
		slices.ContainsFunc(s.runIDs(), func(id RunID) bool { x := s.runs[id]; return x.sv == sv && x.Restart }):
		return inRestart
	case slices.ContainsFunc(sv.After, held):
		return inStop
	case sv.Restart != nil:
		return inBackoff
	case !sv.Wanted && sv.Start == nil && (slices.ContainsFunc(s.blockers(sv), func(x *Run) bool { return x.Stop != nil && !x.Restart && (x.Phase == Live || x.Phase == Spawning) }) || len(sv.StopWaiters) > 0):
		return inStop
	case sv.Start != nil, r != nil && (r.Phase == Spawning || sv.Status == Starting):
		return inStart
	}
	return steady
}

// startBusy says the guard answers a Start of sv busy: the daemon shuts
// down, or sv stops, restarts or is being renamed. A Start of a server
// that is starting joins that start, and one during a backoff starts now.
func (s *State) startBusy(sv *Server) bool {
	k := s.transition(sv)
	return !s.serving() || k == inStop || k == inRestart || s.kindChanged(sv)
}

// A task's exit and a server's readiness cannot stand in for one
// another. Only a fresh run can serve the changed definition.
func (s *State) kindChanged(sv *Server) bool {
	return sv.Start == nil && s.serves(sv) && s.runs[sv.Run].Def.Task != sv.Def.Task
}

// prerequisiteStops says a prerequisite of sv, also through others, is
// stopping or being renamed (inStop): a start of sv that asks for it ends
// busy (askRefusal).
func (s *State) prerequisiteStops(sv *Server) bool {
	return slices.ContainsFunc(s.chain(sv), func(n string) bool {
		e := s.current(n)
		return e != nil && s.transition(e) == inStop
	})
}

// restartBusy says the guard answers a Restart of sv busy: the daemon
// shuts down, sv is in any transition, or a prerequisite of it stops,
// which would end the start busy after the restart stopped sv. Restart
// and the view's CanRestart both ask it.
func (s *State) restartBusy(sv *Server) bool {
	return !s.serving() || s.transition(sv) != steady || s.prerequisiteStops(sv)
}

// canStart says the view offers a Start of sv: the guard takes it, no
// prerequisite stops (the start would end busy), and it has something to
// do: no start is under way (which it would join) and no run serves it.
// During a backoff it starts now.
func (s *State) canStart(sv *Server) bool {
	return !sv.Dropped && !s.startBusy(sv) && s.transition(sv) != inStart && !s.serves(sv) && !s.prerequisiteStops(sv)
}

// canStop says the view offers a Stop of sv: nothing is sealed yet and
// the Stop has something to do. It ends an intent, cancels a start, a
// restart's start or a backoff, stops a run that is not stopping, and
// stops again a run past its stop's deadline, also a removed record's.
func (s *State) canStop(sv *Server) bool {
	if s.sealedOrClosing() || sv.Dropped && sv.Run == "" {
		return false
	}
	if sv.Wanted || sv.Start != nil || sv.Restart != nil {
		return true
	}
	return slices.ContainsFunc(s.blockers(sv), func(r *Run) bool {
		return r.sv == sv && (r.Phase == Spawning || r.Phase == Live) && (r.Stop == nil || r.Stop.Expired || r.Restart)
	})
}

// canRestart says the view offers a Restart of sv: its child runs and
// the guard takes the Restart (restartBusy). A Restart of a stopped
// server starts it, but the view offers a Start for that.
func (s *State) canRestart(sv *Server) bool {
	return !sv.Dropped && sv.Status == Running && !s.restartBusy(sv)
}

// busy answers w Busy.
func (s *State) busy(w WaiterID) { s.reply(w, Outcome{Kind: Busy, Err: ErrBusy}) }
