// Package loop is the daemon's single owner of lifecycle state: the
// servers' intent and history, the run view of every run directory, the
// exit ledger, the callers waiting for answers, the saves and the
// shutdown. One goroutine holds a State and calls Step for every input;
// nothing else changes it.
//
// Step is pure: it reads no clock, starts no goroutine and touches nothing
// of the operating system. It returns effects, which a stateless executor
// carries out, each answered by exactly one result event carrying the
// effect's id. Every precondition of an effect (stop generation, deadline,
// admission, Close) is checked in the step that emits it; once emitted an
// effect counts as possibly executed, and its result is applied or
// dropped here, never by the executor. At most one frame write per
// connection and one save are outstanding at a time, and the next one is
// decided from the state when the previous result arrives.
package loop

import (
	"slices"

	"github.com/padmk/portside/internal/shim/core"
	"github.com/padmk/portside/internal/supervisor/runview"
)

// RunID names one run directory: "<epoch>-<n>", minted by the loop.
type RunID = string

// RecordID names one record's lifetime: a configured server from its
// definition's first load until it is removed, or a temporary copy from
// its creation. The loop mints it ("r<n>") and keeps it in the state file;
// a name reused after a removal is a new record with a new id.
type RecordID string

// WaiterID names a caller waiting for a reply. The caller issues it,
// unique among all it passes to one State; zero means nobody waits.
type WaiterID uint64

// EffectID names one outstanding effect.
type EffectID uint64

// Rev numbers the saves of one State, from 1.
type Rev uint64

// Duration is a length of time in nanoseconds; the loop only passes
// durations to timers.
type Duration int64

// Durations in nanoseconds.
const (
	Millisecond Duration = 1_000_000
	Second               = 1000 * Millisecond
	Minute               = 60 * Second
)

// Waits and limits.
const (
	// DefaultGrace is the wait after SIGINT when a server sets none;
	// TermWait the wait after SIGTERM and KillWait after SIGKILL.
	DefaultGrace = 10 * Second
	TermWait     = 3 * Second
	KillWait     = 5 * Second
	// StopMargin is added to a stop's ladder for its absolute deadline.
	StopMargin = 5 * Second
	// RestartDelay is the first automatic restart's delay, doubling to
	// MaxBackoff; MaxRetries restarts make a round, and a run longer
	// than LongRun starts a new one.
	RestartDelay = Second
	MaxBackoff   = 30 * Second
	MaxRetries   = 5
	LongRun      = Minute
	// SaveRetry is the first wait before a failed save is written again,
	// doubling to MaxBackoff.
	SaveRetry = Second
	// CloseWait bounds Close's wait for outstanding effects.
	CloseWait = 10 * Second
	// DependencyWait is how long a start may wait for its prerequisites
	// without progress.
	DependencyWait = 3 * Minute
	// ShutdownMargin is added to the longest stop under way for the
	// shutdown's absolute deadline.
	ShutdownMargin = 15 * Second
)

// Policy is a server's restart setting.
type Policy uint8

const (
	RestartNo Policy = iota
	RestartOnFailure
	// RestartAlways also restarts a run that exited with code 0.
	RestartAlways
)

// ServerDef is one configured server, or a temporary copy, as far as the
// loop reads it.
type ServerDef struct {
	Name    string
	Port    int
	Restart Policy
	// Grace is the wait after SIGINT; zero means DefaultGrace.
	Grace Duration
	// DependsOn are the direct prerequisites in the order written, the
	// order a start asks for them. The shell validates that every name
	// exists and the graph has no cycle.
	DependsOn []string
	// Task makes the entry a oneshot: it is done when its last run
	// exited with code 0, and never ready otherwise.
	Task bool
	// Enabled false keeps the server out of automatic launches: the
	// restore after a daemon start and a watch restart.
	Enabled bool
	// Digest stands for what a launch reads besides the fields above
	// (command, directory, environment, global launch settings): a run
	// started from another digest or port is restarted by a reload.
	Digest string
}

// clone is d with its own DependsOn: a definition crosses the loop's
// boundary only as a copy.
func (d ServerDef) clone() ServerDef {
	d.DependsOn = slices.Clone(d.DependsOn)
	return d
}

// launchEqual says a run started from a may keep running under b.
func launchEqual(a, b ServerDef) bool { return a.Port == b.Port && a.Digest == b.Digest }

// Launch is the record, name and port one run holds, fixed when the loop
// admits its start and handed to the executor with the run's staging.
type Launch struct {
	Record RecordID
	Name   string
	Port   int
}

// AppliedConfig is the configuration the loop applies: the global settings
// of the file read last (Gen counts the applied ones), with the revision of
// the bytes read and why they did not parse. Published together, so a
// reader never sees a revision with another read's error.
type AppliedConfig struct {
	Gen    uint64
	Global any
	Rev    string
	Err    string
}

// Config is what New reads.
type Config struct {
	Servers []ServerDef
	// Global is the applied configuration's global settings, Rev the
	// revision of the file it was read from and Err why that file did not
	// read ("" when it did). Global nil means no file was read yet.
	Global any
	Rev    string
	Err    string
	// Restore brings back the servers the image wants and no run holds.
	Restore bool
	// Epoch is this daemon's prefix of run ids, unique per state
	// directory.
	Epoch string
	// Boot is the computer's boot id: temporary copies saved under
	// another one are gone.
	Boot string
}

// Status is a server's state as clients see it.
type Status string

const (
	Stopped  Status = "stopped"
	Starting Status = "starting"
	Running  Status = "running"
	Stopping Status = "stopping"
	Crashed  Status = "crashed"
	Exited   Status = "exited"
	// Blocked: the start failed because another server's run holds the
	// port.
	Blocked Status = "blocked"
)

// Notes the loop writes itself.
const (
	NoteDone           = "done"
	NoteExitedOnItsOwn = "exited on its own"
	NoteGaveUp         = "; gave up after 5 restarts"
	NoteRebooted       = "the computer restarted"
	NoteNoFinish       = "the start did not finish within 3m0s"
	// NoteNotStarted begins the note of a renamed server whose start was
	// refused.
	NoteNotStarted = "not started: "
)

// Image is the loop's part of state.json, composed when its save is
// emitted. Applied is the exit ledger, sorted and never pruned: the runs
// whose exits this state directory's history holds. Each Crashes counts
// the applied runs of its server that crashed, so a ledger key and its
// history decision are always in the same file.
type Image struct {
	// Wanted are the records the user wants running, by id.
	Wanted  []RecordID
	Servers []ImageServer
	Applied []RunID
	// NextRecord is the record number the next minted id follows.
	NextRecord uint64
	// Copies are the temporary copies with their definitions and their
	// own intent, which only a daemon of the same Boot restores.
	Copies []ImageCopy
	Boot   string
}

// ImageCopy is one temporary copy. Dismissed: it goes once no run of
// it is left, so the next daemon keeps it only for a run it finds.
// Opaque is the copy's definition as the shell wrote it at admission;
// the loop keeps it unread and hands it back on every snapshot.
type ImageCopy struct {
	ID        RecordID
	Origin    string
	Def       ServerDef
	Opaque    string
	Wanted    bool
	Dismissed bool
}

// ImageServer is one server's entry. SettledAt is the time of the latest
// end, DoneAt of the latest success (Unix nanoseconds). Trigger is the
// trigger of the round the hooks report on.
type ImageServer struct {
	ID      RecordID
	Name    string
	Status  Status
	Note    string
	Retries int
	Crashes int
	// RestartPending: an automatic restart is due or under way and has
	// not spawned yet. Done: the task's latest end was a success.
	RestartPending bool
	Done           bool
	LastExit       ExitFact
	Hooks          HookState
	Schedule       ScheduleState
	SettledAt      int64
	DoneAt         int64
	Trigger        Trigger
}

// HookState is what hook rounds reported for a record, kept so a daemon
// restart neither repeats nor forgets it.
type HookState struct {
	// Streak counts the crashes and failed starts in a row without the
	// record ready in between.
	Streak int
	// Incident is the problem a hook reported that has not ended, "" for
	// none; Since is when it began.
	Incident string
	Since    int64 // Unix nanoseconds; 0 for none
}

// ScheduleState is a record's schedule: the expression its next run was
// computed for, the next run and the latest scheduled run.
type ScheduleState struct {
	Expr       string
	Next, Last int64 // Unix nanoseconds; 0 for none
}

// ExitFact is a record's latest exit: its code when Known, and when the
// run ended by the shim's record of it (zero when the run left none).
type ExitFact struct {
	Code  int
	Known bool
	At    int64 // Unix nanoseconds when the run ended; 0 when it left no end.json
}

// exitFact is the record's exit fact for an ended run's evidence.
func exitFact(ev runview.Evidence) ExitFact {
	return ExitFact{Code: ev.Code, Known: ev.Known, At: ev.At}
}

// OutcomeKind is how a request ended.
type OutcomeKind uint8

const (
	// OK: a Start's run holds a proven session (or already did); a Stop's
	// run is gone and the committed image lacks the server; a Shutdown's
	// final image is written; a Close finished.
	OK OutcomeKind = iota + 1
	// Refused: a start was refused for a reason a retry does not change,
	// or the shell asked for a second Shutdown or Close (Err says why).
	Refused
	// Unknown: no server has that name.
	Unknown
	// Withdrawn: a Stop ended the start before its run was ready
	// (ErrStoppedNotReady).
	Withdrawn
	// Failed: the start failed; Err says why.
	Failed
	// Superseded: a Start wanted the server again before the Stop ended.
	Superseded
	// SaveFailed: the run is gone but the image that keeps it stopped
	// could not be written.
	SaveFailed
	// NotStopped: the stop's deadline came while a run of the server was
	// still there (ErrNotStopped).
	NotStopped
	// PortBusy: the start failed because another server's run holds the
	// port.
	PortBusy
	// Removed: a reload or a dismiss removed the server before its run
	// was ready (ErrRemovedNotReady).
	Removed
	// RunChanged: Stop.Run is no longer the server's live run.
	RunChanged
	// Replaced: the request was decided for a record the name no longer
	// resolves to (removed, or removed and added again).
	Replaced
	// Busy: the server, or the daemon, is in a transition the request
	// cannot join; the caller may retry it in a moment.
	Busy
	// Accepted: a Start or Restart that does not wait for readiness, of a
	// server that depends on others, was admitted and goes on; the step
	// that admitted it decided nothing else for it (acceptAdmitted). The
	// server's view tells how the start ends.
	Accepted
)

// ErrNotStopped is the error of every NotStopped outcome.
const ErrNotStopped = "still running after the stop's deadline"

// ErrServerReplaced is the error of a request decided for a removed record.
const ErrServerReplaced = "server replaced"

// ErrBusy is the error of every Busy outcome.
const ErrBusy = "busy, try again in a moment"

// Outcome is what one waiter gets.
type Outcome struct {
	Kind OutcomeKind
	Err  string
	// Dependency names the prerequisite whose failure failed a start.
	Dependency string
	// Run is the run that answered a start: the run whose session or
	// readiness made it OK, the run a start until ready was bound to and
	// that failed it, or the run a start spawned that ended before its
	// running was proven; "" for any other answer. A failure's output
	// tells why.
	Run RunID
}

// Trigger is what asked for a start.
type Trigger uint8

const (
	// TriggerStart is a user's start, also one a start asks of its
	// prerequisite, a restart's and a reload's.
	TriggerStart Trigger = iota + 1
	// TriggerRestore brings back what the image wants.
	TriggerRestore
	// TriggerSchedule is a due schedule: an active server skips it.
	TriggerSchedule
	// TriggerWatch is a restart for changed files.
	TriggerWatch
	// TriggerAuto is an automatic restart: it asks nothing of its
	// prerequisites and waits through any state of them.
	TriggerAuto
)

// Event is one event of Step's input.
type Event interface{ isEvent() }

// Envelope is one input of Step: an event and the host's time when the
// host received it, Unix nanoseconds. The loop reads no clock; the time of
// an end it decides is At, and the time of a run's end from its own
// record is the shim's, when it left one.
type Envelope struct {
	At int64
	Ev Event
}

// Requests.
type (
	// Start asks for the server to run, with everything it depends on.
	// Trigger is TriggerStart (the zero value means it) or
	// TriggerSchedule; with UntilReady the waiter is answered for the run
	// the request admitted once that run is ready (a task's once it
	// exited 0) rather than once it holds a session (ReadyWaiter).
	Start struct {
		Name       string
		Record     RecordID
		Waiter     WaiterID
		Trigger    Trigger
		UntilReady bool
	}
	// StartTogether admits all targets of a bulk start as one request.
	StartTogether struct{ Targets []Target }
	// Stop asks for the server to stop and stay stopped. Record is the
	// record it was decided for, which may be a removed one still holding
	// a run; "" takes the record the name resolves to. With Run the stop
	// happens only while that run is the server's live one; with Dismiss a
	// temporary copy is removed too.
	Stop struct {
		Name    string
		Record  RecordID
		Waiter  WaiterID
		Run     RunID
		Dismiss bool
	}
	// Restart stops the named servers and starts them again as one: no
	// start of theirs goes ahead before every one of their runs is gone.
	Restart struct{ Targets []Target }
	// WatchRestart restarts Run because its files changed; nobody waits.
	WatchRestart struct {
		Name   string
		Record RecordID
		Run    RunID
	}
	// OverMemory stops Run, over its memory limit, for good: Note says
	// why, and on_crash fires once it ended.
	OverMemory struct {
		Name   string
		Record RecordID
		Run    RunID
		Note   string
	}
	// PortFree says the port a blocked server waited for is free.
	PortFree struct{ Name string }
	// Reload applies a configuration file that parsed, in one step: it
	// starts a new generation with Global, and Rev is the revision of the
	// bytes read. Servers are the configured servers with their launch
	// definitions; CopyDigests refreshes the Digest of temporary copies by
	// name; Rename carries a rename's
	// intent over. Waiter gets OK, with Err saying why the renamed server
	// was not started, "" when it was or none was due.
	Reload struct {
		Rev         string
		Global      any
		Servers     []ServerDef
		CopyDigests map[string]string
		Rename      Rename
		Waiter      WaiterID
	}
	// Rename is a configured server's rename: the configured name To
	// replaces the record From. To starts once the reload applies when
	// From is wanted then; zero for no rename.
	Rename struct {
		From RecordID
		To   string
	}
	// ReadStatus publishes the revision of the configuration file's last read and
	// why that read failed (Err "" when it parsed), applying nothing.
	ReadStatus struct {
		Rev    string
		Err    string
		Waiter WaiterID
	}
	// AddCopy adds a temporary copy of the configured server Origin with
	// the frozen definition Def and its opaque Definition.
	AddCopy struct {
		Origin     string
		Def        ServerDef
		Definition string
		Waiter     WaiterID
	}
	// Shutdown ends the daemon: starts are refused, Stops under way get
	// until the deadline, then the final image is written. With All every
	// run is stopped too (stop-all); without it the runs keep running
	// (detach).
	Shutdown struct {
		Waiter WaiterID
		All    bool
		// Within is a stop-all's deadline from now, which the host takes
		// from the absolute deadline its caller armed when the stop-all
		// began: the shutdown is answered there, not before, unless every
		// run was released. Zero: the longest stop under way and
		// ShutdownMargin.
		Within Duration
	}
	// Close ends the loop: no new work, outstanding effects are waited
	// for until CloseWait, every waiter left is answered.
	Close struct{ Waiter WaiterID }
	// Abandon says the caller of a start stopped waiting (its deadline
	// passed, or it went away): its waiter gets no answer, and the start
	// it asked for goes on.
	Abandon struct{ Waiter WaiterID }
)

// Target is one server of a StartTogether or Restart and the caller
// waiting for its start; with UntilReady the caller waits as Start's
// does.
type Target struct {
	Name       string
	Record     RecordID
	Waiter     WaiterID
	UntilReady bool
}

// Results and unsolicited events.
type (
	// Readiness is one readiness check of a held run (its port and
	// health path, ready_log and ready_after, combined by the executor).
	// Reason says why not.
	Readiness struct {
		Run    RunID
		Ready  bool
		Reason string
	}
	// RunResult answers a RunEffect, WriteSignal, CloseConn or Discard.
	// Ev is the run view's result event, nil for effects that have none.
	RunResult struct {
		ID EffectID
		Ev runview.Event
	}
	// Staged answers Stage. A failure leaves nothing to discard.
	Staged struct {
		ID   EffectID
		Run  RunID
		Fail *StageFailure
	}
	// Published answers Publish. OK means the rename happened.
	Published struct {
		ID  EffectID
		Run RunID
		OK  bool
	}
	// Forked answers Fork. OK means the shim process was created.
	Forked Published
	// Saved answers a Save; Err is "" when the image is durable.
	Saved struct {
		ID  EffectID
		Err string
	}
	// Retired answers a Retire; Err is "" when the directory is out of
	// the inventory.
	Retired struct {
		ID  EffectID
		Err string
	}
	// Fired answers an Arm.
	Fired struct{ ID EffectID }
	// Frame is a frame, the end of file read on a run's connection, or
	// the exit of a launched shim (runview.ChildExited).
	Frame struct{ Ev runview.Event }
)

// StageFailure is why the executor could not stage a run: Text is the
// start's note and error; PortBusy says a process the loop does not know
// holds the server's port, which makes the server Blocked.
type StageFailure struct {
	Text     string
	PortBusy bool
}

func (Start) isEvent()         {}
func (StartTogether) isEvent() {}
func (Restart) isEvent()       {}
func (WatchRestart) isEvent()  {}
func (OverMemory) isEvent()    {}
func (PortFree) isEvent()      {}
func (Reload) isEvent()        {}
func (ReadStatus) isEvent()    {}
func (AddCopy) isEvent()       {}
func (Readiness) isEvent()     {}
func (Stop) isEvent()          {}
func (Shutdown) isEvent()      {}
func (Close) isEvent()         {}
func (Abandon) isEvent()       {}
func (Staged) isEvent()        {}
func (Published) isEvent()     {}
func (Forked) isEvent()        {}
func (RunResult) isEvent()     {}
func (Saved) isEvent()         {}
func (Retired) isEvent()       {}
func (Fired) isEvent()         {}
func (Frame) isEvent()         {}
func (HookCrashed) isEvent()   {}
func (HookProblem) isEvent()   {}
func (HookRecovered) isEvent() {}
func (SetSchedule) isEvent()   {}
func (ScheduleRan) isEvent()   {}

// Effect is one output of Step that the executor carries out and answers.
// Hook results and schedule results: the shell decides whether a hook
// or a schedule acts; what they leave durable is an event keyed by the
// record it belongs to, and the loop stores it. A record no longer in
// the loop takes nothing.
type (
	// HookCrashed counts a crash, or a start that failed before a run ran,
	// in Record's streak. Incident, when set, is the problem a hook that
	// ran reported, opened at Since unless an incident is open already.
	HookCrashed struct {
		Record   RecordID
		Incident string
		Since    int64
	}
	// HookProblem opens an incident of Record that no crash caused
	// (on_unready), with the same rule as HookCrashed's Incident.
	HookProblem struct {
		Record   RecordID
		Incident string
		Since    int64
	}
	// HookRecovered ends Record's streak and its incident.
	HookRecovered struct{ Record RecordID }
	// SetSchedule sets Record's schedule expression and its next run; an
	// empty Expr with a zero Next clears the schedule.
	SetSchedule struct {
		Record RecordID
		Expr   string
		Next   int64
	}
	// ScheduleRan records that a scheduled run of Record began at At.
	ScheduleRan struct {
		Record RecordID
		At     int64
	}
)

type Effect interface{ EffectID() EffectID }

type (
	// Stage prepares Run's directory and lock with the frozen definition.
	Stage struct {
		ID     EffectID
		Run    RunID
		Launch Launch
	}
	// Publish renames the staged directory. Fork hands the lock to the
	// shim and closes the daemon's copy, even on failure.
	Publish struct {
		ID  EffectID
		Run RunID
	}
	Fork Publish
	// RunEffect is an effect of the run view, from d4 or the inventory.
	RunEffect struct {
		ID EffectID
		E  runview.Effect
	}
	// WriteSignal writes a signal request on a proven connection.
	WriteSignal struct {
		ID   EffectID
		Run  RunID
		Conn uint64
		N    uint64
		Sig  core.Sig
	}
	// CloseConn closes a run's connection.
	CloseConn struct {
		ID   EffectID
		Run  RunID
		Conn uint64
	}
	// Discard removes a staged, unpublished directory and closes its
	// lock.
	Discard struct {
		ID           EffectID
		Run          RunID
		renameFailed bool
	}
	// Retire takes a published run directory that must not run out of
	// the inventory, closing the daemon's lock of it first. Its answer is
	// Retired.
	Retire struct {
		ID  EffectID
		Run RunID
	}
	// Save writes the image durably. Final marks the last one.
	Save struct {
		ID    EffectID
		Rev   Rev
		Image Image
		Final bool
	}
	// Arm is a timer: Fired after After.
	Arm struct {
		ID    EffectID
		After Duration
	}
	// Log writes Text to the daemon's log: a background action dropped
	// because its record was replaced or removed, or skipped while a
	// prerequisite stops. Nil acknowledgment.
	Log struct {
		ID   EffectID
		Text string
	}
	// StartFailed reports a start that failed before a run ran: the
	// executor counts the crash and runs on_crash, with no notification.
	StartFailed struct {
		ID     EffectID
		Server string
		Err    string
	}
)

func (e Publish) EffectID() EffectID     { return e.ID }
func (e Fork) EffectID() EffectID        { return e.ID }
func (e Stage) EffectID() EffectID       { return e.ID }
func (e RunEffect) EffectID() EffectID   { return e.ID }
func (e WriteSignal) EffectID() EffectID { return e.ID }
func (e CloseConn) EffectID() EffectID   { return e.ID }
func (e Discard) EffectID() EffectID     { return e.ID }
func (e Retire) EffectID() EffectID      { return e.ID }
func (e Save) EffectID() EffectID        { return e.ID }
func (e Arm) EffectID() EffectID         { return e.ID }
func (e StartFailed) EffectID() EffectID { return e.ID }
func (e Log) EffectID() EffectID         { return e.ID }

// Reply answers a waiter. It needs no result.
type Reply struct {
	Waiter  WaiterID
	Outcome Outcome
}

// Out is what one Step returns. Accepted is the outstanding effect whose
// result the step applied, 0 for none: an executor registers a resource
// its result hands over (a staged directory, a connection) only for that
// effect.
type Out struct {
	Effects  []Effect
	Replies  []Reply
	Accepted EffectID
}
