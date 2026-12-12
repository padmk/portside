package loop

import (
	"strconv"

	"github.com/padmk/portside/internal/supervisor/runview"
)

// Each effect has one answer kind. A result is applied only when its id is
// outstanding and it has that kind, for the same run and, for a probe or a
// dial, the same attempt (the Try that numbers the run's waits). Anything
// else is ignored and the effect stays outstanding:
//
//	WriteSignal, CloseConn, Discard, StartFailed  nil acknowledgment
//	Retire                     Retired
//	Stage                      runview.Staged
//	RunEffect Publish          runview.PublishDone
//	RunEffect Launch           runview.ShimForked
//	RunEffect ProbeRun         runview.Probed, same Try
//	RunEffect Dial             runview.Dialed, same Try
//	RunEffect CreateReady      runview.ReadyCreated
//	RunEffect FireRecover      nil acknowledgment
//	RunEffect ReadLog          runview.LogRead
//	RunEffect CreateSettled    runview.SettledCreated
//	RunEffect FireEffects      runview.Fired
//	RunEffect Remove           nil acknowledgment
//	Save                       Saved (see saved)
//	Arm                        Fired (see fired)

// answersRun reports whether ev is the answer eff expects.
func answersRun(eff Effect, ev runview.Event) bool {
	switch x := eff.(type) {
	case WriteSignal, CloseConn, Discard, StartFailed, Log:
		return ev == nil
	case Stage:
		r, ok := ev.(runview.Staged)
		return ok && r.Run == x.Run
	case RunEffect:
		return answersEffect(x.E, ev)
	}
	return false
}

// answersEffect is the answer table of the run view's effects.
func answersEffect(e runview.Effect, ev runview.Event) bool {
	switch x := e.(type) {
	case runview.StageDir:
		r, ok := ev.(runview.Staged)
		return ok && r.Run == x.Run
	case runview.Publish:
		r, ok := ev.(runview.PublishDone)
		return ok && r.Run == x.Run
	case runview.Launch:
		r, ok := ev.(runview.ShimForked)
		return ok && r.Run == x.Run
	case runview.ProbeRun:
		r, ok := ev.(runview.Probed)
		return ok && r.Try == x.Try
	case runview.Dial:
		r, ok := ev.(runview.Dialed)
		return ok && r.Try == x.Try
	case runview.CreateReady:
		r, ok := ev.(runview.ReadyCreated)
		return ok && r.Run == x.Run
	case runview.FireRecover, runview.Remove:
		return ev == nil
	case runview.ReadLog:
		r, ok := ev.(runview.LogRead)
		return ok && r.Run == x.Run
	case runview.CreateSettled:
		r, ok := ev.(runview.SettledCreated)
		return ok && r.Run == x.Run
	case runview.FireEffects:
		r, ok := ev.(runview.Fired)
		return ok && r.Run == x.Run
	}
	return false
}

// takesFrame reports whether an unsolicited event may enter the run view:
// a connection's frame or end, of the run that holds that connection, or a
// launched child's exit. Any other event is an answer, and answers come
// only as results of their effects.
func (s *State) takesFrame(ev runview.Event) bool {
	var on runview.On
	switch x := ev.(type) {
	case runview.ChildExited:
		return true
	case runview.StatusFrame:
		on = x.On
	case runview.ErrorFrame:
		on = x.On
	case runview.AckFrame:
		on = x.On
	case runview.EOF:
		on = x.On
	default:
		return false
	}
	r := s.rv.Run(on.Run)
	return on.Conn != 0 && r != nil && r.Conn() == on.Conn
}

// replaced answers or logs a request decided for a record the name no
// longer resolves to: a user's request is refused with ErrServerReplaced,
// a background action (background true) is dropped with a log line.
func (s *State) replaced(w WaiterID, background bool, what, name string) {
	if background {
		s.emit(func(id EffectID) Effect {
			return Log{ID: id, Text: what + " of " + strconv.Quote(name) + " dropped: the server was replaced or removed"}
		})
	}
	s.reply(w, Outcome{Kind: Replaced, Err: ErrServerReplaced})
}
