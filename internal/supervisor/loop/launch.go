package loop

import "github.com/padmk/portside/internal/supervisor/runview"

// From d0 until cleanup or settlement, s.runs holds the name and port.
// The one outstanding effect for the reservation is its phase. A result
// of another kind or run leaves it outstanding.
//
//	Stage ─┬─► Publish ─┬─► Fork ─► run view (d4 and settlement)
//	       │            ├─► Retire (renamed but cut)
//	       └─► Discard ◄┘          (cut or rename failed)

// launchWanted is checked just before both the rename and the fork.
func (s *State) launchWanted(r *Run) bool {
	return s.serving() && !r.sv.Dropped && r.Stop == nil && !r.Restart && !r.Stale
}

func (s *State) staged(e Staged) {
	if x, ok := s.out[e.ID].(Stage); !ok || x.Run != e.Run {
		return
	}
	r := s.acceptLaunch(e.ID, e.Run)
	switch {
	case e.Fail != nil:
		s.spawnFailed(r, *e.Fail)
		s.released(r.ID)
	case s.launchWanted(r):
		s.emit(func(id EffectID) Effect { return Publish{ID: id, Run: r.ID} })
	default:
		s.discard(r, false)
	}
}

func (s *State) published(e Published) {
	if x, ok := s.out[e.ID].(Publish); !ok || x.Run != e.Run {
		return
	}
	r := s.acceptLaunch(e.ID, e.Run)
	switch {
	case !e.OK:
		s.discard(r, true)
	case s.launchWanted(r):
		s.emit(func(id EffectID) Effect { return Fork{ID: id, Run: r.ID} })
	default:
		s.emit(func(id EffectID) Effect { return Retire{ID: id, Run: r.ID} })
	}
}

func (s *State) forked(e Forked) {
	if x, ok := s.out[e.ID].(Fork); !ok || x.Run != e.Run {
		return
	}
	r := s.acceptLaunch(e.ID, e.Run)
	r.awaitingProof = true
	s.feed(runview.ForkResult{Lane: runview.Lane{Run: r.ID}, Server: r.Server, Port: r.Def.Port, Record: string(r.Record), OK: e.OK})
}

func (s *State) acceptLaunch(id EffectID, run RunID) *Run {
	delete(s.out, id)
	s.o.Accepted = id
	return s.runs[run]
}

func (s *State) discard(r *Run, renameFailed bool) {
	s.emit(func(id EffectID) Effect { return Discard{ID: id, Run: r.ID, renameFailed: renameFailed} })
}

// A failed retirement is shown on the record. The directory is left for
// the next inventory, which settles it as a run that never ran.
func (s *State) retiredResult(e Retired) {
	x, ok := s.out[e.ID].(Retire)
	if !ok {
		return
	}
	r := s.acceptLaunch(e.ID, x.Run)
	if sv := r.sv; e.Err != "" && sv.Run == r.ID {
		sv.Note = "could not retire the directory of a cut start: " + e.Err
	}
	s.finishCut(r.ID, false)
}

// Only the cleanup's answer releases the name. A restart waiting for the
// name to be released keeps its own start.
func (s *State) finishCut(id RunID, renameFailed bool) {
	r := s.runs[id]
	switch {
	case renameFailed:
		s.spawnFailed(r, StageFailure{Text: "could not publish the run directory"})
	case !s.serving():
		s.answerStarts(r, Outcome{Kind: Busy, Err: ErrBusy})
	case !r.sv.Wanted:
		s.answerStarts(r, Outcome{Kind: Withdrawn, Err: ErrStoppedNotReady})
	}
	s.released(id)
}

// mustStop says a run proven now must stop. Otherwise the shutdown stops
// every run, and a run stops when its record is removed, it is no longer
// its server's live run, its server is not wanted, or a start of its server
// waits.
func (s *State) mustStop(r *Run) bool {
	sv := r.sv
	return s.shut != nil && s.shut.All || sv.Dropped || sv.Run != r.ID || !sv.Wanted || sv.Start != nil
}
