package loop

import (
	"slices"
	"strconv"

	"github.com/padmk/portside/internal/supervisor/runview"
)

// This file holds what restarts a server: the policy after a run ended
// (R-backoff-budget, the cases of R-drained), the Restart request and its
// barrier (R-restart), the watch restart (R-watch), and the memory stop
// (R-memory), which ends the intent instead.

// TaskSucceeded reports whether this run ended naturally with a successful task exit.
func (r Run) TaskSucceeded() bool {
	return r.Def.Task && r.Exit.Known && r.Exit.Code == 0 && !r.Exit.Stopped
}

// applyExit applies a run's end to its record: status, note, history,
// and whether a restart is due. on_crash (Crash) fires only for a crash
// or a memory stop with no restart due.
func (s *State) applyExit(r *Run) {
	sv := r.sv
	ev := r.Exit
	own := sv.Run == r.ID
	at := s.endedAt(ev)
	s.markSettled(sv, at)
	sv.Exit = sv.Settled
	crash := !ev.Stopped && (!ev.Known || ev.Code != 0)
	if crash {
		sv.Crashes++
	}
	if !own {
		r.Crash = crash
		return
	}
	if r.seen && !ev.Stopped {
		// The restart policy decides what follows the exit of a run this
		// daemon watched, not the restore.
		sv.saved = false
	}
	switch {
	case ev.Stopped && r.Memory != "":
		sv.Status, sv.Note = Crashed, r.Memory
		r.Crash = true
		return
	case ev.Stopped:
		sv.Status, sv.Note = Stopped, ""
		return
	case r.TaskSucceeded():
		sv.Status, sv.Note, sv.Done, sv.DoneAt = Exited, NoteDone, sv.Settled, at
		if sv.Start == nil {
			sv.Wanted = false
			s.answerAll(sv, Outcome{Kind: OK})
		}
		return
	case !crash:
		sv.Status, sv.Note = Exited, NoteExitedOnItsOwn
	case ev.Known:
		sv.Status, sv.Note = Crashed, "exited with code "+strconv.Itoa(ev.Code)
	default:
		sv.Status, sv.Note = Crashed, "its process ended"
	}
	s.answerFirstFailure(sv, r)
	if sv.Start != nil {
		// A start asked while the run ended follows it; the request that
		// asked for it reset the budget, a restore or an automatic start
		// keeps it.
		sv.Note = ""
		return
	}
	due := sv.Wanted && (crash && sv.Def.Restart != RestartNo || !crash && sv.Def.Restart == RestartAlways)
	if due && s.backoff(sv, ev) {
		return
	}
	if crash || due {
		sv.Status = Crashed
		r.Crash = true
	}
	s.unwant(sv, sv.Note)
}

// answerUnresolved answers the starts of a launch whose spawn job did not
// answer. A live run whose end is being settled keeps them until the end
// is known: answerFirstFailure then answers them with the exit. Any other
// launch counts as started, the helper not having answered yet.
func (s *State) answerUnresolved() {
	for _, id := range s.runIDs() {
		r := s.runs[id]
		if !r.unresolved {
			continue
		}
		if v := s.rv.Run(r.ID); r.Phase == Live && v != nil && v.Kind == runview.Ended {
			continue
		}
		r.unresolved = false
		s.answerStarts(r, Outcome{Kind: Unresolved, Err: "its helper has not answered yet"})
	}
}

// answerFirstFailure answers the starts waiting for a run that ended
// before its running was proven: they fail with the run's exit, naming
// that run so the answer carries its own output. The restart policy goes
// on in the background, whatever the answer says. A run proven running is
// answered by answer, once its image is durable.
func (s *State) answerFirstFailure(sv *Server, r *Run) {
	if r.seen || len(sv.StartWaiters) == 0 {
		return
	}
	for _, w := range sv.StartWaiters {
		s.reply(w, Outcome{Kind: Failed, Err: sv.Note, Run: r.ID})
	}
	sv.StartWaiters = nil
}

// backoff is the retry budget: it arms the next automatic restart and
// reports true, or false once the round gave up. A run longer than
// LongRun starts a new round.
func (s *State) backoff(sv *Server, ev runview.Evidence) bool {
	if Duration(ev.UptimeMs)*Millisecond > LongRun {
		sv.Retries = 0
	}
	if sv.Retries >= MaxRetries {
		sv.Note += NoteGaveUp
		return false
	}
	d := min(RestartDelay<<sv.Retries, MaxBackoff)
	sv.Retries++
	sv.Restart = &restart{}
	if s.serving() {
		sv.Restart.Timer = s.arm(d, timer{kind: tBackoff, sv: sv})
	}
	return true
}

// backoffFired is the end of the backoff: the restart becomes an
// automatic start once the run is released.
func (s *State) backoffFired(sv *Server, id EffectID) {
	if sv.Restart == nil || sv.Restart.Timer != id {
		return
	}
	sv.Restart, sv.auto = nil, true
}

// Barrier is one restart's barrier (R-restart): its members' starts wait
// until every one of its runs is released.
type Barrier struct {
	Members []*Server
	Runs    []RunID
}

// restart is the Restart request: every target's run stops, keeping its
// intent, and every target's start waits until all of their runs are
// released (one barrier). The guard answers busy, before anything
// changes, every target while the daemon shuts down, and each target that
// is in any transition (starting, restart due, stopping, restarting or
// being renamed).
func (s *State) restart(e Restart) {
	if !s.serving() {
		for _, tg := range e.Targets {
			s.busy(tg.Waiter)
		}
		return
	}
	busy := make([]bool, len(e.Targets))
	for i, tg := range e.Targets {
		if sv := s.current(tg.Name); sv != nil && sv.ID == tg.Record {
			// A prerequisite that is stopping or being renamed would end
			// the start busy after this stopped sv: refuse before.
			busy[i] = s.transition(sv) != steady || slices.ContainsFunc(s.chain(sv), func(n string) bool {
				e := s.current(n)
				return e != nil && (s.transition(e) == inStop || s.transition(e) == inRename)
			})
		}
	}
	b := &Barrier{}
	req := s.next()
	for i, tg := range e.Targets {
		sv := s.current(tg.Name)
		switch {
		case sv == nil:
			s.reply(tg.Waiter, Outcome{Kind: Unknown, Err: "unknown server " + strconv.Quote(tg.Name)})
			continue
		case sv.ID != tg.Record:
			s.replaced(tg.Waiter, false, "restart", tg.Name)
			continue
		case busy[i]:
			s.busy(tg.Waiter)
			continue
		}
		for _, w := range sv.StopWaiters {
			s.reply(w, Outcome{Kind: Superseded})
		}
		sv.StopWaiters = nil
		sv.Wanted, sv.Retries, sv.Restart, sv.auto, sv.saved = true, 0, nil, false, false
		for _, r := range s.blockers(sv) {
			b.Runs = addRun(b.Runs, r.ID)
			if r.sv == sv && r.sv.Run == r.ID && (r.Phase == Spawning || r.Phase == Live) {
				r.Restart = true
				if r.Stop == nil || r.Stop.Expired {
					s.stopRun(r)
				}
			}
		}
		if sv.Start == nil {
			sv.Start = &Attempt{Trigger: TriggerStart, Req: req, Asked: req}
		}
		sv.Start.Explicit = true
		switch {
		case tg.Waiter == 0:
		case tg.UntilReady:
			// Bound to the fresh run, never to the one this stops.
			sv.ReadyWaiters = append(sv.ReadyWaiters, ReadyWaiter{ID: tg.Waiter})
		default:
			sv.StartWaiters = append(sv.StartWaiters, tg.Waiter)
		}
		if tg.Waiter != 0 {
			sv.asked, sv.explicit = req, true
		}
		if !slices.Contains(b.Members, sv) {
			b.Members = append(b.Members, sv)
		}
	}
	for _, sv := range b.Members {
		if sv.Start != nil {
			sv.Start.Barrier = b
		}
	}
}

func addRun(ids []RunID, id RunID) []RunID {
	if slices.Contains(ids, id) {
		return ids
	}
	return append(ids, id)
}

// watchRestart restarts Run because its files changed: only an enabled
// server's current run, held and not stopping, with no start under way.
// A restart whose start askRefusal would refuse is skipped with a log
// line before the run is signalled, so the run goes on.
func (s *State) watchRestart(e WatchRestart) {
	sv := s.current(e.Name)
	if sv == nil || sv.ID != e.Record {
		s.replaced(0, true, "watch restart", e.Name)
		return
	}
	if !s.serving() || !sv.Def.Enabled || sv.Run != e.Run || sv.Start != nil || !sv.Wanted {
		return
	}
	r := s.runs[sv.Run]
	if r.Phase != Live || !r.Held || r.Stop != nil {
		return
	}
	req := s.next()
	a := &Attempt{Trigger: TriggerWatch, Req: req, Asked: req}
	if why := s.refusal(sv, a); why != "" {
		s.emit(func(id EffectID) Effect {
			return Log{ID: id, Text: "watch restart of " + strconv.Quote(e.Name) + " skipped: " + why}
		})
		return
	}
	sv.Retries = 0
	r.Restart = true
	sv.Start = a
	s.beginStop(r)
}

// overMemory stops Run, over its memory limit, for good: the intent
// ends with the note, and on_crash fires once the run ended.
func (s *State) overMemory(e OverMemory) {
	sv := s.current(e.Name)
	if sv == nil || sv.ID != e.Record {
		s.replaced(0, true, "memory stop", e.Name)
		return
	}
	if s.sealedOrClosing() || sv.Run != e.Run || sv.Start != nil {
		return
	}
	r := s.runs[sv.Run]
	if r.Phase != Live || !r.Held || r.Stop != nil {
		return
	}
	r.Memory = e.Note
	sv.Note, sv.Wanted, sv.Restart = e.Note, false, nil
	sv.Stopped = s.next()
	s.answerAll(sv, Outcome{Kind: Failed, Err: e.Note})
	s.beginStop(r)
}
