package runview

import "github.com/padmk/portside/internal/shim/core"

// Event is an input of Daemon.Step: a message of the lifecycle core, an
// effect's result, a frame or a timer.
type Event interface{ isEvent() }

// Effect is a command for the shell. A Now effect is carried out in the
// step that returns it; the others of one run in order by that run's
// goroutine (its lane, RunOf), the rest in order by the daemon's own lane.
type Effect interface{ isEffect() }

// Now is an effect the shell carries out before it takes the next event:
// a report, or a write to or the close of a run's connection. No step
// lies between deciding a write and handing it to the connection, so a
// write cannot outlive the session that decided it, and a close comes
// before anything the connection's writer still holds (which it drops).
type Now interface {
	Effect
	isNow()
}

// Report is a message to the lifecycle core (the contract of design
// section 4.4).
type Report interface {
	Now
	isReport()
}

// Lane names the run an event or effect belongs to.
type Lane struct{ Run string }

func (l Lane) lane() string { return l.Run }

// Try is the lane of a wait's result or timer, with the wait's number
// (Run.Op): Step drops one of a wait the run has left.
type Try struct {
	Lane
	Op uint32
}

func (t Try) op() uint32 { return t.Op }

// On is the lane of a frame or end of file, with the connection it was
// read from: Step drops one of a connection the run no longer holds.
type On struct {
	Lane
	Conn uint64
}

func (o On) conn() uint64 { return o.Conn }

// RunOf is the lane of an effect or event: its run id, or "" for the
// daemon's own.
func RunOf(x any) string {
	if l, ok := x.(interface{ lane() string }); ok {
		return l.lane()
	}
	return ""
}

// Found is one visible run directory read by the inventory.
type Found struct {
	ID, Server string
	Port       int
	// Record is the record the run's spec names, "" when none.
	Record string
	SpecOK bool
	Task   bool // the kind at launch, even if the configuration has changed
}

// Evidence is classify's evidence for an ended run, T2's input.
type Evidence struct {
	End  EndKind
	Code int
	// Known is whether Code is known; Stopped whether the end followed an
	// executed stop request.
	Known, Stopped bool
	// UptimeMs is how long the leader ran, from end.json; 0 when the run
	// left no end.json.
	UptimeMs int64
	// At is when the leader ended, from end.json; zero when the run left
	// no end.json.
	At int64 // Unix nanoseconds when the leader ended; 0 when unknown
}

// Messages of the lifecycle core (design section 4.4).
type (
	// Withdraw drops the run's signal request, sent or not; the core
	// sends it when the stop that asked for the signal no longer stands.
	Withdraw struct{ Lane }
	// Signal asks for Sig on the run's proven session; the core sends the
	// next only after Signalled.
	Signal struct {
		Lane
		Sig core.Sig
	}
	// ExitApplied says the run's exit is in a committed save; Crash is
	// whether T4 fires on_crash.
	ExitApplied struct {
		Lane
		Crash bool
	}
)

// Events of the inventory, the spawn job, classify, the session,
// settlement and timers.
type (
	Inventoried struct{ Found []Found }

	// ForkResult hands the run view a published run after the fork
	// attempt. A failed fork is classified from the files and lock.
	ForkResult struct {
		Lane
		Server, Record string
		Port           int
		OK             bool
	}

	Probed struct {
		Try
		Inputs Inputs
	}
	Dialed struct {
		Try
		Conn uint64
	}
	StatusFrame struct {
		On
		Status core.Status
	}
	// ErrorFrame is an error reply. Version is its code "version": the
	// shim is of another protocol level. Any other code is a mistake of
	// this daemon's, and the shim closes the connection.
	ErrorFrame struct {
		On
		Version bool
	}
	AckFrame struct {
		On
		N      uint64
		Result core.Result
	}
	EOF struct{ On }
	// ChildExited and StartTimeout belong to the spawn job, which spans
	// several waits: they act only while the run is Launched, which it is
	// once.
	ChildExited  struct{ Lane }
	ReadyMatched struct{ Lane }
	ReadyCreated struct {
		Lane
		OK bool
	}

	LogRead        struct{ Lane }
	SettledCreated struct {
		Lane
		OK bool
	}
	Fired struct{ Lane }

	Deadline     struct{ Try }
	StartTimeout struct{ Lane }
	Redial       struct{ Try }
	Backoff      struct{ Try }
	Retry        struct{ Try }
)

// A run's timers. Step takes one only while Daemon.Timers lists it.
func (Deadline) timer()     {}
func (StartTimeout) timer() {}
func (Redial) timer()       {}
func (Backoff) timer()      {}
func (Retry) timer()        {}

func (Withdraw) isEvent()       {}
func (Signal) isEvent()         {}
func (ExitApplied) isEvent()    {}
func (Inventoried) isEvent()    {}
func (ForkResult) isEvent()     {}
func (Probed) isEvent()         {}
func (Dialed) isEvent()         {}
func (StatusFrame) isEvent()    {}
func (ErrorFrame) isEvent()     {}
func (AckFrame) isEvent()       {}
func (EOF) isEvent()            {}
func (ChildExited) isEvent()    {}
func (ReadyMatched) isEvent()   {}
func (ReadyCreated) isEvent()   {}
func (LogRead) isEvent()        {}
func (SettledCreated) isEvent() {}
func (Fired) isEvent()          {}
func (Deadline) isEvent()       {}
func (StartTimeout) isEvent()   {}
func (Redial) isEvent()         {}
func (Backoff) isEvent()        {}
func (Retry) isEvent()          {}

// Reports to the lifecycle core (design section 4.4).
type (
	// Held is a proven session, again for each valid status pushed on it
	// and when the run becomes ready. For a run of a spawn job it is the
	// job's success.
	Held struct {
		Lane
		Ready  bool
		Status core.Status
	}
	// Recorded is a run that is neither held nor ended; at the inventory
	// it introduces the run with its name and port.
	Recorded struct {
		Lane
		Server string
		Port   int
		Record string
		Why    Why
	}
	// SpawnFailed: classify found a published run that never ran.
	SpawnFailed struct{ Lane }
	// SpawnUnresolved: d4 ended without a proven session and classify
	// found no reason to call the start failed.
	SpawnUnresolved struct{ Lane }
	Signalled       struct {
		Lane
		Result core.Result
	}
	// RunEnded is T2's input, offered until ExitApplied (again by each
	// daemon that finds the run unsettled).
	RunEnded struct {
		Lane
		Exit Evidence
	}
	// Released: the run holds its name and port no longer.
	Released struct{ Lane }
)

// Run effects (lane Run).
type (
	ProbeRun struct{ Try }
	Dial     struct{ Try }
	// CloseConn and SendSignal are Now effects.
	CloseConn struct {
		Lane
		Conn uint64
	}
	SendSignal struct {
		Lane
		Conn uint64
		N    uint64
		Sig  core.Sig
	}
	CreateReady   struct{ Lane }
	FireRecover   struct{ Lane }
	ReadLog       struct{ Lane }
	CreateSettled struct{ Lane }
	// FireEffects is T4: the daemon's log line, the notification and, with
	// Crash, on_crash.
	FireEffects struct {
		Lane
		Server string
		Crash  bool
	}
	// Remove takes the directory away, best effort: rename to .trash-,
	// delete; nothing waits for it.
	Remove struct{ Lane }
)

func (Held) isEffect()            {}
func (Recorded) isEffect()        {}
func (SpawnFailed) isEffect()     {}
func (SpawnUnresolved) isEffect() {}
func (Signalled) isEffect()       {}
func (RunEnded) isEffect()        {}
func (Released) isEffect()        {}
func (Held) isNow()               {}
func (Recorded) isNow()           {}
func (SpawnFailed) isNow()        {}
func (SpawnUnresolved) isNow()    {}
func (Signalled) isNow()          {}
func (RunEnded) isNow()           {}
func (Released) isNow()           {}
func (CloseConn) isNow()          {}
func (SendSignal) isNow()         {}
func (Held) isReport()            {}
func (Recorded) isReport()        {}
func (SpawnFailed) isReport()     {}
func (SpawnUnresolved) isReport() {}
func (Signalled) isReport()       {}
func (RunEnded) isReport()        {}
func (Released) isReport()        {}
func (ProbeRun) isEffect()        {}
func (Dial) isEffect()            {}
func (CloseConn) isEffect()       {}
func (SendSignal) isEffect()      {}
func (CreateReady) isEffect()     {}
func (FireRecover) isEffect()     {}
func (ReadLog) isEffect()         {}
func (CreateSettled) isEffect()   {}
func (FireEffects) isEffect()     {}
func (Remove) isEffect()          {}
