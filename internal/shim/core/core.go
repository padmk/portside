// Package core is the shim's pure state machine (design sections 3.3 to
// 3.5): Step takes the state and one event and returns the next state and
// the effects the shell carries out, in order. The shell feeds each
// effect's result back as the next event. The core reads no clock and
// touches nothing of the operating system.
//
// The shell runs one effect at a time from one queue. It reads a frame
// only when Reading is true and the queue is empty, accepts only when
// Accepting is true, and reports the leader's end or a recount tick only
// with an empty queue, so every request is decided and executed with no
// other group event in between.
package core

// Proto is the protocol level (section 4.3).
const Proto = 1

// Phase is the shim's state (section 3.3).
type Phase uint8

const (
	Init Phase = iota
	Gated
	Running
	Exited
	Ending
	Ended
)

func (p Phase) String() string {
	return [...]string{"init", "gated", "running", "exited", "ending", "ended"}[p]
}

// Sig is a signal a request may ask for.
type Sig uint8

const (
	SigInt Sig = iota + 1
	SigTerm
	SigKill
)

// Result is an ack's result (section 3.4).
type Result uint8

const (
	Delivered Result = iota + 1
	Empty
	Refused
	Failed
)

// Errno is the outcome of a kill.
type Errno uint8

const (
	OK Errno = iota
	ESRCH
	EOther
)

// Exit is the leader's outcome. Signal is the number of the signal that
// ended it, 0 when it exited.
type Exit struct {
	Code   int
	Signal int
}

// LogPos is a log position (section 7).
type LogPos struct{ Gen, Off int }

// Status is the whole state as the protocol sends it (section 4.2).
type Status struct {
	Proto   int
	ID      string
	Phase   Phase
	PGID    int
	HasExit bool
	Exit    Exit
	Members int // -1 when it could not be taken
	LastSig uint64
	// LastKind is the signal LastSig asked for, so a new daemon continues
	// the stop ladder where the last one left it.
	LastKind Sig
}

// State is everything the shim decides from.
type State struct {
	ID       string
	Phase    Phase
	PGID     int
	LogStart LogPos
	HasExit  bool
	Exit     Exit
	Members  int
	LastSig  uint64
	LastKind Sig
	// Conn is the connection being served, 0 while accepting; Hello is
	// whether its hello was answered.
	Conn  uint64
	Hello bool
	// Scope is the launch in a scope cgroup; Swept is set once a SIGKILL
	// was executed there, after which every census that finds members
	// kills the scope again (a member may fork during a sweep).
	Scope, Swept bool
	// Counting is a membership check in flight; Writing an end.json write
	// in flight.
	Counting, Writing bool
}

// Msg is a frame the daemon sends.
type Msg struct {
	Kind  MsgKind
	Proto int
	N     uint64
	Sig   Sig
}

// MsgKind is a request type (section 4.2).
type MsgKind uint8

const (
	MsgHello MsgKind = iota + 1
	MsgSignal
	MsgBad
)

// Events.
type (
	Event interface{ isEvent() }

	Boot        struct{ ID string }
	LockChecked struct{ OK bool }
	SpecRead    struct {
		Err   SpecErr
		Scope bool
	}
	Listening   struct{ OK bool }
	GateStarted struct {
		OK   bool
		PGID int
	}
	BannerWritten struct {
		OK  bool
		Pos LogPos
	}
	ChildWritten struct{ OK bool }
	GateReleased struct{}
	Accepted     struct{ Conn uint64 }
	Frame        struct {
		Conn uint64
		Msg  Msg
	}
	Closed struct{ Conn uint64 }
	// Killed is a Kill's outcome, with the request it answers.
	Killed struct {
		Conn  uint64
		N     uint64
		Sig   Sig
		Errno Errno
	}
	LeaderEnded struct{ Exit Exit }
	Counted     struct{ Members int }
	Recount     struct{}
	Drained     struct{}
	EndWritten  struct{ OK bool }
)

// SpecErr is the outcome of step s2.
type SpecErr uint8

const (
	SpecOK SpecErr = iota
	SpecLevel
	SpecOther
)

func (Boot) isEvent()          {}
func (LockChecked) isEvent()   {}
func (SpecRead) isEvent()      {}
func (Listening) isEvent()     {}
func (GateStarted) isEvent()   {}
func (BannerWritten) isEvent() {}
func (ChildWritten) isEvent()  {}
func (GateReleased) isEvent()  {}
func (Accepted) isEvent()      {}
func (Frame) isEvent()         {}
func (Closed) isEvent()        {}
func (Killed) isEvent()        {}
func (LeaderEnded) isEvent()   {}
func (Counted) isEvent()       {}
func (Recount) isEvent()       {}
func (Drained) isEvent()       {}
func (EndWritten) isEvent()    {}

// Effects, one per step of section 3.4 and per frame written.
type (
	Effect interface{ isEffect() }

	CheckLock   struct{}
	ReadSpec    struct{}
	Listen      struct{}
	StartGate   struct{}
	WriteBanner struct{}
	// WriteChild writes child.json (F1).
	WriteChild struct {
		PGID     int
		LogStart LogPos
	}
	ReleaseGate struct{}
	SendStatus  struct {
		Conn   uint64
		Status Status
	}
	SendAck struct {
		Conn   uint64
		N      uint64
		Result Result
	}
	// SendError answers a hello of another protocol level (section 4.3).
	SendError struct{ Conn uint64 }
	CloseConn struct{ Conn uint64 }
	// Kill signals the group for request N of connection Conn; the shell
	// feeds Killed with the same Conn, N and Sig before any other event.
	Kill struct {
		PGID int
		Sig  Sig
		N    uint64
		Conn uint64
	}
	Count struct{}
	// KillScope sends SIGKILL to every process of the scope but the shim.
	KillScope struct{}
	Drain     struct{}
	// WriteEnd writes end.json (F3); Stopped records that a stop request
	// was executed, so the exit is not taken for a failure.
	WriteEnd struct {
		Exit    Exit
		Stopped bool
	}
	// Retire is s13: close the socket, reap the leader, exit 0.
	Retire struct{}
	// Quit exits with Code before the gate opened.
	Quit struct{ Code int }
)

func (CheckLock) isEffect()   {}
func (ReadSpec) isEffect()    {}
func (Listen) isEffect()      {}
func (StartGate) isEffect()   {}
func (WriteBanner) isEffect() {}
func (WriteChild) isEffect()  {}
func (ReleaseGate) isEffect() {}
func (SendStatus) isEffect()  {}
func (SendAck) isEffect()     {}
func (SendError) isEffect()   {}
func (KillScope) isEffect()   {}
func (CloseConn) isEffect()   {}
func (Kill) isEffect()        {}
func (Count) isEffect()       {}
func (Drain) isEffect()       {}
func (WriteEnd) isEffect()    {}
func (Retire) isEffect()      {}
func (Quit) isEffect()        {}

// Accepting is whether the session goroutine is in accept (section 3.5,
// step 1): only once the gate is open, never after F3.
func (s State) Accepting() bool {
	return s.Conn == 0 && (s.Phase == Running || s.Phase == Exited || s.Phase == Ending)
}

// Reading is whether the session reads the next frame.
func (s State) Reading() bool { return s.Conn != 0 }

// WantsRecount is whether the 50 ms membership timer runs (s10).
func (s State) WantsRecount() bool { return s.Phase == Exited && !s.Counting }

// Status is the state as sent.
func (s State) Status() Status {
	return Status{Proto: Proto, ID: s.ID, Phase: s.Phase, PGID: s.PGID, HasExit: s.HasExit, Exit: s.Exit, Members: s.Members, LastSig: s.LastSig, LastKind: s.LastKind}
}

// Step applies one event.
func Step(s State, ev Event) (State, []Effect) {
	before := s.Status()
	var out []Effect
	switch e := ev.(type) {
	case Boot:
		s.ID, s.Members = e.ID, -1
		out = append(out, CheckLock{})
	case LockChecked:
		out = append(out, ok(e.OK, ReadSpec{}))
	case SpecRead:
		s.Scope = e.Scope
		switch e.Err {
		case SpecOK:
			out = append(out, Listen{})
		case SpecLevel:
			out = append(out, Quit{Code: 3})
		default:
			out = append(out, Quit{Code: 2})
		}
	case Listening:
		out = append(out, ok(e.OK, StartGate{}))
	case GateStarted:
		if !e.OK {
			out = append(out, Quit{Code: 2})
			break
		}
		s.Phase, s.PGID = Gated, e.PGID
		out = append(out, WriteBanner{})
	case BannerWritten:
		s.LogStart = e.Pos
		out = append(out, ok(e.OK, WriteChild{PGID: s.PGID, LogStart: e.Pos}))
	case ChildWritten:
		out = append(out, ok(e.OK, ReleaseGate{}))
	case GateReleased:
		s.Phase = Running
	case Accepted:
		s.Conn, s.Hello = e.Conn, false
	case Frame:
		out = s.frame(e, out)
	case Closed:
		if e.Conn == s.Conn {
			s.Conn, s.Hello = 0, false
		}
	case Killed:
		out = s.killed(e, out)
	case LeaderEnded:
		if s.Phase == Running {
			s.Phase, s.HasExit, s.Exit = Exited, true, e.Exit
			out = s.count(out)
		}
	case Counted:
		s.Counting, s.Members = false, e.Members
		switch {
		case s.Phase == Exited && e.Members == 0:
			s.Phase = Ending
			out = append(out, Drain{})
		case s.Swept && e.Members > 0:
			out = append(out, KillScope{})
		}
	case Recount:
		out = s.count(out)
	case Drained:
		s.Writing = true
		out = append(out, WriteEnd{Exit: s.Exit, Stopped: s.LastSig > 0})
	case EndWritten:
		// A failed write ends the run as well: the daemon classifies its
		// exit from the other evidence.
		s.Writing, s.Phase = false, Ended
		out = append(out, Retire{})
	}
	if s.Hello && s.Conn != 0 && s.Status() != before && s.Phase != Ended {
		out = append(out, SendStatus{Conn: s.Conn, Status: s.Status()})
	}
	return s, out
}

// ok is next when the step succeeded and exit 2 otherwise.
func ok(good bool, next Effect) Effect {
	if good {
		return next
	}
	return Quit{Code: 2}
}

// killed answers a signal request with its result; a delivered or empty
// one is recorded as the last signal.
func (s *State) killed(e Killed, out []Effect) []Effect {
	res := Failed
	switch e.Errno {
	case OK:
		res = Delivered
	case ESRCH:
		res = Empty
	case EOther:
	}
	if res != Failed {
		s.LastSig, s.LastKind = e.N, e.Sig
		s.Swept = s.Swept || s.Scope && e.Sig == SigKill
	}
	if e.Conn == s.Conn {
		out = append(out, SendAck{Conn: e.Conn, N: e.N, Result: res})
	}
	return s.count(out)
}

func (s *State) count(out []Effect) []Effect {
	if s.Counting || s.Phase < Running || s.Phase > Exited {
		return out
	}
	s.Counting = true
	return append(out, Count{})
}

// frame handles one frame of the session (section 3.5) and a signal
// request (the table after section 3.4).
func (s *State) frame(e Frame, out []Effect) []Effect {
	if e.Conn != s.Conn {
		return out
	}
	if !s.Hello {
		if e.Msg.Kind != MsgHello {
			s.Conn = 0
			return append(out, CloseConn{Conn: e.Conn})
		}
		if e.Msg.Proto != Proto {
			s.Conn = 0
			return append(out, SendError{Conn: e.Conn}, CloseConn{Conn: e.Conn})
		}
		s.Hello = true
		return append(out, SendStatus{Conn: e.Conn, Status: s.Status()})
	}
	if e.Msg.Kind != MsgSignal {
		s.Conn, s.Hello = 0, false
		return append(out, CloseConn{Conn: e.Conn})
	}
	if s.Phase != Running && s.Phase != Exited {
		return append(out, SendAck{Conn: e.Conn, N: e.Msg.N, Result: Refused})
	}
	return append(out, Kill{PGID: s.PGID, Sig: e.Msg.Sig, N: e.Msg.N, Conn: e.Conn})
}
