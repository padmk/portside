package loop

import "slices"

// admission is a start waiter a step admitted for a server that depends
// on others, which that step's end may answer Accepted.
type admission struct {
	sv *Server
	w  WaiterID
}

// waitForStart adds w, the waiter of a start that does not wait for
// readiness, to sv's start waiters. A user's request (user) of a server
// that depends on others waits for them, which may take minutes, so its
// waiter is noted for acceptAdmitted.
func (s *State) waitForStart(sv *Server, w WaiterID, user bool) {
	sv.StartWaiters = append(sv.StartWaiters, w)
	if user && len(sv.Def.DependsOn) > 0 {
		s.accepting = append(s.accepting, admission{sv: sv, w: w})
	}
}

// acceptAdmitted ends the step that admitted starts of servers that depend
// on others: each waiter that step left waiting is answered Accepted and
// leaves the start, which goes on. It runs after settle, so an answer the
// step decided (a refusal, a busy prerequisite, a port held, a run already
// serving) is the waiter's one answer and Accepted is never a second.
func (s *State) acceptAdmitted() {
	for _, a := range s.accepting {
		waits := slices.Contains(a.sv.StartWaiters, a.w)
		a.sv.StartWaiters = slices.DeleteFunc(a.sv.StartWaiters, func(x WaiterID) bool { return x == a.w })
		if waits {
			s.reply(a.w, Outcome{Kind: Accepted})
		}
	}
	s.accepting = nil
}
