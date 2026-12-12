package loop

import (
	"maps"
	"slices"
	"strconv"

	"github.com/padmk/portside/internal/supervisor/runview"
)

// Errors of the shutdown and Close.
const (
	ErrClosedBeforeSave = "the daemon stopped before it could save the state"
	ErrDeadlineNoSave   = "the final state was not written before the shutdown's deadline"
)

// shutdown begins the shutdown: admission closes, starts not yet spawned
// are answered busy, a restart due is left to the next daemon, and with All
// every live run is stopped. One absolute deadline bounds it: a
// stop-all's own (Within) when its caller gave one, so a run that is
// classified again, or proven late and stopped then, has until that
// deadline.
func (s *State) shutdown(e Shutdown) {
	if !s.serving() {
		s.reply(e.Waiter, Outcome{Kind: Refused, Err: ErrShuttingDown})
		return
	}
	s.shut = &shutdown{Waiter: e.Waiter, All: e.All, Stage: draining}
	s.feed(runview.CloseAdmission{All: e.All})
	for _, sv := range s.servers {
		if sv.Restart != nil {
			sv.Restart.Timer = 0
		}
		if sv.Run == "" || sv.Start != nil {
			// A start not spawned yet is answered busy, so its caller
			// retries into the next daemon; the intent stays for it.
			sv.Start = nil
			s.answerAll(sv, Outcome{Kind: Busy, Err: ErrBusy})
		}
	}
	longest := Duration(0)
	for _, id := range slices.Sorted(maps.Keys(s.runs)) {
		r := s.runs[id]
		if e.All && r.Phase == Live {
			s.beginStop(r)
		}
		if r.Stop != nil && !r.Stop.Expired {
			longest = max(longest, s.ladder(r))
		}
	}
	wait := longest + ShutdownMargin
	if e.All && e.Within > 0 {
		wait = e.Within
	}
	s.shut.Deadline = s.arm(wait, timer{kind: tShutdown})
}

// Leftover is a run the loop still holds: one not known to have ended.
type Leftover struct {
	ID     RunID
	Server string
	Port   int
	// Held: its shim answers on a proven session.
	Held bool
	// Why is the reason it is left, for the user.
	Why string
}

// Left is the stop-all verdict: every run the loop still holds, in id
// order, whatever its phase, since only the run view's release says that
// a run's processes are gone. A stop-all succeeds when it is empty; at
// its deadline it lists what remains.
func (s *State) Left() []Leftover {
	out := make([]Leftover, 0, len(s.runs))
	for _, id := range s.runIDs() {
		r := s.runs[id]
		out = append(out, Leftover{ID: r.ID, Server: r.Server, Port: r.Def.Port, Held: r.Held, Why: s.leftWhy(r)})
	}
	return out
}

// leftWhy says why r is still held: what a stop-all lists for it.
func (s *State) leftWhy(r *Run) string {
	switch {
	case r.Phase == Spawning:
		return "its start was not settled"
	case r.Phase != Live:
		return "it ended, and its helper did not finish"
	case r.Held && r.Stop != nil && r.Stop.Expired:
		return "it was still running after its stop's last signal"
	case r.Held:
		return "it was still running"
	}
	if v := s.rv.Run(r.ID); v != nil {
		switch v.Why {
		case runview.WhySilent:
			return "its helper does not respond"
		case runview.WhyVersion:
			return "it was started by another version"
		case runview.WhySurvivors:
			return "its helper is gone, but processes of its group remain"
		case runview.WhyUnreadable:
			return "its spec.json cannot be read"
		case runview.WhyPending:
		}
	}
	return "it was not classified yet"
}

// grace is the wait after r's SIGINT.
func (s *State) grace(r *Run) Duration {
	if r.Def.Grace > 0 {
		return r.Def.Grace
	}
	return DefaultGrace
}

// ladder is the longest a stop of r may take: its absolute deadline.
func (s *State) ladder(r *Run) Duration {
	return s.grace(r) + TermWait + KillWait + StopMargin
}

// sealCheck seals once nothing the shutdown waits for is left: no spawn
// job unanswered, no end unsettled and no stop under way.
func (s *State) sealCheck() {
	if s.shut == nil || s.shut.Stage != draining || s.closing != nil {
		return
	}
	for _, r := range s.runs {
		switch {
		case r.Phase == Spawning, r.Phase == Ended, r.Phase == Applied:
			return
		case r.Phase == Live && s.shut.All:
			// An expired stop sends nothing more, but the run may still
			// stop, or prove its session again and get a new stop: the
			// shutdown stays open until the run ends or its deadline.
			return
		case r.Stop != nil && !r.Stop.Expired:
			return
		}
	}
	s.seal()
}

// seal ends the draining: nothing is signalled from now on, and the final
// save goes out once no save is in flight.
func (s *State) seal() { s.shut.Stage = sealing }

// resolve answers every waiter left, each from its own server's and
// run's state: once the final save answered (written says whether it
// worked, err why not), or at the shutdown's deadline, whichever comes
// first. The save drains on its own after that.
func (s *State) resolve(written bool, err string) {
	if s.shut.Resolved {
		return
	}
	s.shut.Resolved = true
	for _, sv := range s.servers {
		s.answerLeft(sv, startLeft(s.runs[sv.Run]))
		for _, w := range sv.StopWaiters {
			s.reply(w, s.stopLeft(sv, written || s.durable(sv, false), err))
		}
		sv.StopWaiters = nil
	}
	if written {
		s.reply(s.shut.Waiter, Outcome{Kind: OK})
	} else {
		s.reply(s.shut.Waiter, Outcome{Kind: SaveFailed, Err: err})
	}
	s.shut.Waiter = 0
}

// startLeft answers a start the daemon ends before it is decided.
func startLeft(r *Run) Outcome {
	if r != nil && r.Phase == Spawning {
		return Outcome{Kind: Unresolved, Err: "the daemon stopped while the server was starting"}
	}
	return Outcome{Kind: Refused, Err: ErrShuttingDown}
}

// stopLeft is the answer to a Stop of sv the daemon ends before it is
// decided: NotStopped while a run of its name is still there, else its
// intent and its save decide.
func (s *State) stopLeft(sv *Server, written bool, err string) Outcome {
	switch {
	case len(s.blockers(sv)) > 0:
		return notStopped
	case sv.Wanted:
		return Outcome{Kind: Superseded}
	case written:
		return Outcome{Kind: OK}
	default:
		return Outcome{Kind: SaveFailed, Err: ErrStopNotSaved + err}
	}
}

// close is Close: nothing new starts; the connections the loop holds are
// closed; the outstanding effects are waited for. At
// CloseWait the waiters are answered, but the loop keeps taking results
// and handing back what they return until none is outstanding: only then
// is it closed.
func (s *State) close(e Close) {
	if s.closing != nil {
		s.reply(e.Waiter, Outcome{Kind: Refused, Err: ErrClosed})
		return
	}
	s.closing = &closing{Waiter: e.Waiter}
	for i := range s.rv.Runs {
		if v := &s.rv.Runs[i]; v.Conn() != 0 {
			s.closeConn(v.ID, v.Conn())
		}
	}
	s.closing.Deadline = s.arm(CloseWait, timer{kind: tClose})
}

// closeCheck ends Close once no effect but a timer is outstanding.
func (s *State) closeCheck() {
	if s.closing == nil {
		return
	}
	if s.Outstanding() == 0 {
		s.answerClose(false)
		s.closed = true
	}
}

// answerClose answers every waiter left, once: at CloseWait with the
// number of effects still out, or when the last one answered.
func (s *State) answerClose(timedOut bool) {
	if s.closing.Answered {
		return
	}
	s.closing.Answered = true
	n := s.Outstanding()
	for _, sv := range s.servers {
		s.answerLeft(sv, startLeft(s.runs[sv.Run]))
		for _, w := range sv.StopWaiters {
			s.reply(w, s.stopLeft(sv, s.durable(sv, false), ErrClosedBeforeSave))
		}
		sv.StopWaiters = nil
	}
	if s.shut != nil && s.shut.Waiter != 0 {
		s.reply(s.shut.Waiter, Outcome{Kind: SaveFailed, Err: ErrClosedBeforeSave})
		s.shut.Waiter = 0
	}
	if timedOut {
		s.reply(s.closing.Waiter, Outcome{Kind: Failed, Err: strconv.Itoa(n) + " effects did not answer"})
	} else {
		s.reply(s.closing.Waiter, Outcome{Kind: OK})
	}
}
