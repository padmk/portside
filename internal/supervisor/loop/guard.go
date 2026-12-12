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

// busy answers w Busy.
func (s *State) busy(w WaiterID) { s.reply(w, Outcome{Kind: Busy, Err: ErrBusy}) }
