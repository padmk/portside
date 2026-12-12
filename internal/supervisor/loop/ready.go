package loop

import (
	"slices"
	"strconv"

	"github.com/padmk/portside/internal/shim/core"
	"github.com/padmk/portside/internal/supervisor/runview"
)

// readiness applies one readiness check of a live run (R-ready). The
// first ready check of the server's current run asks the run view to
// record readiness (F2), which fires on_recover once and latches
// Run.Ready through Held; a check that fails after that is a loss, one
// before it a reason the note shows. A task is never ready: its success
// is its exit.
func (s *State) readiness(e Readiness) {
	r := s.runs[e.Run]
	if r == nil || r.Phase != Live {
		return
	}
	sv := r.sv
	current := r.Held && r.Stop == nil && sv.Run == r.ID && !r.Def.Task && sv.Start == nil
	switch {
	case !e.Ready && (r.Ready || r.matched):
		// A loss counts also while the run stops or its session is
		// re-proven: a start that keeps it finds it not ready.
		r.Lost = e.Reason
		if r.Lost == "" {
			r.Lost = "not ready"
		}
	case !e.Ready:
		if current && e.Reason != "" {
			sv.Note = e.Reason
		}
	case current:
		r.Lost, sv.Note, r.checked = "", "", true
		if !r.Ready {
			r.matched = true
			s.feed(runview.ReadyMatched{Lane: runview.Lane{Run: r.ID}})
		}
	}
}

// serves says r is ready for its dependents and its ready waiters: it
// became ready (F2), a check of this daemon found it ready, and none
// found it lost since.
func serves(r *Run) bool { return r.Ready && r.checked && r.Lost == "" }

// running says the last status read on r's proven session shows its
// child running: the current evidence a start's answer and a
// dependent's admission need besides readiness.
func running(r *Run) bool { return r.Phase == Live && r.Held && r.Snap.Phase == core.Running }

// ReadyWaiter is a caller of a start until ready, bound to the run its
// request admitted: Run is "" while the start it asked for or joined has
// not spawned (spawn binds it then), else that run, the one run that can
// answer it. Success needs that run's readiness, checked by this daemon,
// with the intent durable, or for a task that run's exit with code 0; a
// run that lost its readiness waits for it to come back. The
// run's end, a Stop of it, its replacement or the failure of its start
// answers the waiter as not ready; a successor never serves it. Its
// deadline is the caller's, who abandons it (Abandon) and leaves the
// start to go on.
type ReadyWaiter struct {
	ID  WaiterID
	Run RunID
}

// Errors of a start until ready that the run it was bound to did not
// serve.
const (
	ErrStoppedNotReady  = "stopped before it was ready"
	ErrReplacedNotReady = "its run was replaced before it was ready"
	ErrRemovedNotReady  = "removed before it was ready"
	ErrEndedNotReady    = "its run ended before it was ready"
)

// bindReady binds the ready waiters of sv's start to run, its spawn.
func bindReady(sv *Server, run RunID) {
	for i := range sv.ReadyWaiters {
		if sv.ReadyWaiters[i].Run == "" {
			sv.ReadyWaiters[i].Run = run
		}
	}
}

// answerReady answers each ready waiter of sv that its run decided.
func (s *State) answerReady(sv *Server) {
	sv.ReadyWaiters = slices.DeleteFunc(sv.ReadyWaiters, func(w ReadyWaiter) bool {
		o, ok := s.readyVerdict(sv, w)
		if ok {
			if o.Kind == OK {
				o.Run = w.Run
			}
			s.reply(w.ID, o)
		}
		return ok
	})
}

// readyVerdict is the answer the run of w gives it now, false while it
// gives none. A waiter not bound yet waits for its start, whose end
// before a spawn answers it (answerAll).
func (s *State) readyVerdict(sv *Server, w ReadyWaiter) (Outcome, bool) {
	if w.Run == "" {
		return Outcome{}, false
	}
	r := s.runs[w.Run]
	switch {
	case r == nil:
		return Outcome{Kind: Failed, Err: ErrEndedNotReady, Run: w.Run}, true
	case r.failure.Kind != 0:
		o := r.failure
		o.Run = r.ID
		return o, true
	case r.Memory != "":
		return Outcome{Kind: Failed, Err: r.Memory, Run: r.ID}, true
	case r.Phase == Ended || r.Phase == Applied:
		return endVerdict(r), true
	case sv.Dropped:
		return Outcome{Kind: Removed, Err: ErrRemovedNotReady}, true
	case r.Restart || sv.Run != r.ID || sv.Start != nil:
		return Outcome{Kind: Failed, Err: ErrReplacedNotReady}, true
	case r.Stop != nil:
		return Outcome{Kind: Withdrawn, Err: ErrStoppedNotReady}, true
	case r.Def.Task:
		return Outcome{}, false
	case serves(r) && running(r) && sv.Wanted && s.durable(sv, true):
		return Outcome{Kind: OK}, true
	}
	return Outcome{}, false
}

// endVerdict is the answer an ended run gives the ready waiters bound to
// it: a task's natural exit 0 serves them; any other end fails them with
// what ended the run.
func endVerdict(r *Run) Outcome {
	ev := r.Exit
	why := ""
	switch {
	case r.TaskSucceeded():
		return Outcome{Kind: OK}
	case ev.Stopped:
		return Outcome{Kind: Withdrawn, Err: ErrStoppedNotReady}
	case ev.End == runview.NeverRan:
		why = neverRan
	case ev.End == runview.Rebooted:
		why = NoteRebooted
	case ev.Known && ev.Code == 0:
		why = NoteExitedOnItsOwn
	case ev.Known:
		why = "exited with code " + strconv.Itoa(ev.Code)
	default:
		why = "its process ended"
	}
	return Outcome{Kind: Failed, Err: why, Run: r.ID}
}

// abandon drops the waiter w of a start its caller no longer waits for:
// nothing answers it, and the start it asked for goes on.
func (s *State) abandon(w WaiterID) {
	if w == 0 {
		return
	}
	for _, sv := range s.servers {
		sv.StartWaiters = slices.DeleteFunc(sv.StartWaiters, func(x WaiterID) bool { return x == w })
		sv.ReadyWaiters = slices.DeleteFunc(sv.ReadyWaiters, func(x ReadyWaiter) bool { return x.ID == w })
	}
}
