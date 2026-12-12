package loop

import "github.com/padmk/portside/internal/supervisor/runview"

// A run's launch reservation is the loop's hold on its run directory from
// the staging until the run view releases the run. The name and port stay
// reserved for all of that time. A phase names the effect that holds the
// directory's lock, or the proof the run waits for:
//
//	staging ─┬─► publishing ─┬─► forking ─► proving ─► proven ─► reaping
//	         │               └─► retiring ⇄ backoff
//	         └─► cancelling
//
// A staged directory the loop does not publish is discarded (cancelling).
// A published one the loop no longer wants is retired (retiring), so it
// never runs. The run view hears of a cut, and releases the run, only after
// the discard or the retirement answered.

// launchPhase is where a run's launch reservation stands. nil means no
// effect of the reservation is out.
type launchPhase interface{ launchPhase() }

type (
	// staging: StageDir is out; the staged directory comes back with its
	// result.
	staging struct{}
	// publishing: Publish is out; the rename holds the lock until its
	// result.
	publishing struct{}
	// forking: Launch is out; the fork holds the lock until its result.
	forking struct{}
	// proving: the shim was forked, or its fork failed; the run view
	// proves its session or settles the run.
	proving struct{}
	// proven: the session is proven and the run is wanted, or it is
	// stopping under a caller's stop.
	proven struct{}
	// reaping: a fork proven after its stop was answered, or with no stop
	// standing, is being stopped by a ladder of its own.
	reaping struct{}
	// cancelling: a staged directory is being discarded; the run view
	// gets outcome once the discard answers.
	cancelling struct{ outcome runview.PublishOutcome }
	// retiring: a published directory is being retired. attempts counts
	// the failed tries before this one.
	retiring struct{ attempts int }
	// backoff: a retirement failed and the next try is due when timer
	// fires.
	backoff struct {
		attempts int
		timer    EffectID
	}
)

func (staging) launchPhase()    {}
func (publishing) launchPhase() {}
func (forking) launchPhase()    {}
func (proving) launchPhase()    {}
func (proven) launchPhase()     {}
func (reaping) launchPhase()    {}
func (cancelling) launchPhase() {}
func (retiring) launchPhase()   {}
func (backoff) launchPhase()    {}

// Events of a launch reservation: the loop's decisions and the answers of
// its effects. transitionLaunch applies each one that fits the phase and
// ignores the rest.
type (
	// lEmitPublish: Publish was emitted for the staged directory.
	lEmitPublish struct{}
	// lCancelStaged: the staged directory is not to be published; it is
	// discarded, and the run view hears of the cut once that answers.
	lCancelStaged struct{}
	// lPublished: Publish answered with the rename's outcome.
	lPublished struct{ outcome runview.PublishOutcome }
	// lEmitLaunch: Launch was emitted for the published run.
	lEmitLaunch struct{}
	// lForked: ShimForked answered; OK says whether the fork happened.
	lForked struct{}
	// lProven: the run view proved the session held.
	lProven struct{}
	// lReap: a ladder of the run's own begins, for a run proven while it
	// must stop.
	lReap struct{}
	// lDiscarded: the discard answered.
	lDiscarded struct{}
	// lRetired: a retirement answered; err is "" when it succeeded.
	lRetired struct{ err string }
	// lBackoff: a retirement's backoff fired.
	lBackoff struct{ timer EffectID }
)

// RetireRetries is how many times a failed retirement is tried again. The
// wait before each try doubles from Second.
const RetireRetries = 3

// transitionLaunch is the one place a run's launch reservation changes.
func (s *State) transitionLaunch(r *Run, ev any) {
	switch e := ev.(type) {
	case lEmitPublish:
		if _, ok := r.launch.(staging); ok {
			r.launch = publishing{}
		}
	case lCancelStaged:
		if _, ok := r.launch.(staging); ok {
			s.discard(r, runview.PublishCancelled)
		}
	case lPublished:
		s.published(r, e.outcome)
	case lEmitLaunch:
		if _, ok := r.launch.(publishing); ok {
			if !s.admitting() {
				// Admission closed after the publication (an update or a
				// stop-all): a fork not yet dispatched is refused.
				r.launch = retiring{}
				s.emitRetire(r.ID)
				return
			}
			r.launch = forking{}
			s.emitRun(runview.Launch{Lane: runview.Lane{Run: r.ID}})
		}
	case lForked:
		if _, ok := r.launch.(forking); ok {
			r.launch = proving{}
		}
	case lProven:
		if _, ok := r.launch.(proving); ok {
			r.launch = proven{}
		}
	case lReap:
		if _, ok := r.launch.(proven); ok {
			r.launch = reaping{}
		}
	case lDiscarded:
		if c, ok := r.launch.(cancelling); ok {
			r.launch = nil
			s.feed(runview.PublishDone{Lane: runview.Lane{Run: r.ID}, Outcome: c.outcome})
		}
	case lRetired:
		s.retired(r, e.err)
	case lBackoff:
		if b, ok := r.launch.(backoff); ok && b.timer == e.timer && s.closing == nil {
			r.launch = retiring{attempts: b.attempts}
			s.emitRetire(r.ID)
		}
	}
}

// published applies the answer of a rename. A directory the loop still
// wants is launched by the run view; one it does not want is retired, and
// a failed rename is discarded, the run view told of the failure once the
// discard answered.
func (s *State) published(r *Run, outcome runview.PublishOutcome) {
	if _, ok := r.launch.(publishing); !ok {
		return
	}
	switch {
	case outcome != runview.PublishedOK:
		s.discard(r, outcome)
	case s.launchWanted(r):
		s.feed(runview.PublishDone{Lane: runview.Lane{Run: r.ID}, Outcome: runview.PublishedOK})
	default:
		r.launch = retiring{}
		s.emitRetire(r.ID)
	}
}

// discard hands r's staged directory to a discard, which the run view's
// cut outcome follows.
func (s *State) discard(r *Run, outcome runview.PublishOutcome) {
	r.launch = cancelling{outcome: outcome}
	s.emit(func(id EffectID) Effect { return Discard{ID: id, Run: r.ID} })
}

// retired applies a retirement's answer. A failure is shown on the record
// and tried again after a backoff, up to RetireRetries times; then the run
// is released anyway, and the next daemon settles what is left as a run
// that never ran.
func (s *State) retired(r *Run, err string) {
	c, ok := r.launch.(retiring)
	if !ok {
		return
	}
	if err == "" {
		s.release(r)
		return
	}
	if sv := r.sv; sv.Run == r.ID {
		sv.Note = "could not retire the directory of a cut start: " + err
	}
	if c.attempts >= RetireRetries {
		s.release(r)
		return
	}
	t := s.arm(Second<<c.attempts, timer{kind: tRetire, run: r.ID})
	r.launch = backoff{attempts: c.attempts + 1, timer: t}
}

// release ends r's reservation: the run view may release the run.
func (s *State) release(r *Run) {
	r.launch = nil
	s.feed(runview.PublishDone{Lane: runview.Lane{Run: r.ID}, Outcome: runview.PublishCancelled})
}

// admitting says a fork may still be dispatched: the run view admits
// spawns and the loop is not closing.
func (s *State) admitting() bool {
	return s.rv.Admitting() && s.closing == nil
}

// launchWanted says a published directory of r may launch: nothing has
// cut the start and the loop is not closing.
func (s *State) launchWanted(r *Run) bool {
	return s.closing == nil && !r.sv.Dropped && r.Stop == nil && !r.Restart && !r.Stale
}

// mustStop says a run proven now must stop. Otherwise the shutdown stops
// every run, and a run stops when its record is removed, it is no longer
// its server's live run, its server is not wanted, or a start of its server
// waits.
func (s *State) mustStop(r *Run) bool {
	sv := r.sv
	return s.shut != nil && s.shut.All || sv.Dropped || sv.Run != r.ID || !sv.Wanted || sv.Start != nil
}

// emitRun hands a run view effect out.
func (s *State) emitRun(e runview.Effect) {
	s.emit(func(id EffectID) Effect { return RunEffect{ID: id, E: e} })
}

// emitRetire hands a published directory's retirement out.
func (s *State) emitRetire(run RunID) {
	s.emit(func(id EffectID) Effect { return Retire{ID: id, Run: run} })
}
