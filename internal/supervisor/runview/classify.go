// Package runview is the daemon's pure view of shim runs (design sections
// 5 and 6): the inventory, classify, the spawn job, the session and
// settlement. It owns run directories, names and
// ports; intent, restarts, answers to the user and the stop ladder belong
// to the lifecycle core, which it talks to through the messages and
// reports of design section 4.4. Daemon.Step takes one event and returns
// the effects the shell carries out; it reads no clock and touches
// nothing of the operating system.
package runview

// Lock is the result of the lock test of a run directory.
type Lock uint8

const (
	LockUnknown Lock = iota
	LockFree
	LockHeld
)

// Hello is the result of a connection attempt with hello (row C5).
type Hello uint8

const (
	SessionNone Hello = iota
	SessionProven
	SessionOtherLevel
	SessionSilent
)

// Membership is the membership of a dead shim's group (row C4).
type Membership uint8

const (
	MembersUnknown Membership = iota
	MembersNone
	MembersAlive
)

// Inputs are what classify reads, in order: the lock first, then the
// files, then a session or the membership.
type Inputs struct {
	Lock Lock
	// FilesOK is false when spec.json or a present fact cannot be read.
	FilesOK bool
	Child   bool // F1
	Ready   bool // F2
	End     bool // F3
	EndCode int
	// EndStopped is end.json's record that a stop request was executed.
	EndStopped bool
	// EndUptimeMs is end.json's run time of the leader; EndAt its end time.
	EndUptimeMs int64
	EndAt       int64 // Unix nanoseconds; 0 for none
	Settled     bool  // F4
	// BootSpec and BootNow are empty when they could not be read.
	BootSpec, BootNow string
	Members           Membership
	Session           Hello
}

// Verdict is the kind of a classify result.
type Verdict uint8

const (
	VHeld Verdict = iota + 1
	VRecorded
	VEnded
	VSettled
)

// Why is the reason of a Recorded run (section 5).
type Why uint8

const (
	WhyPending Why = iota
	WhySilent
	WhyVersion
	WhySurvivors
	WhyUnreadable
)

// EndKind is the kind of an Ended run.
type EndKind uint8

const (
	NeverRan EndKind = iota + 1
	ExitedRun
	Lost
	Rebooted // C3: the run did not survive a reboot
)

// Result is what classify concludes.
type Result struct {
	Verdict Verdict
	Why     Why
	End     EndKind
	Code    int
	Known   bool // Code is known
	Stopped bool // the exit followed an executed stop request
}

// Classify is section 6.2, row for row. Only the lock holder's session can
// prove a run held, and only positive evidence read with the lock free
// ends it; every read error keeps the run recorded.
func Classify(in Inputs) Result {
	if in.Lock == LockUnknown || !in.FilesOK {
		return Result{Verdict: VRecorded, Why: WhyUnreadable} // C6
	}
	if in.Lock == LockHeld {
		switch in.Session {
		case SessionProven:
			return Result{Verdict: VHeld}
		case SessionOtherLevel:
			return Result{Verdict: VRecorded, Why: WhyVersion}
		default:
			return Result{Verdict: VRecorded, Why: WhySilent}
		}
	}
	switch {
	case in.Settled:
		return Result{Verdict: VSettled}
	case !in.Child:
		return Result{Verdict: VEnded, End: NeverRan} // C1
	case in.End:
		return Result{Verdict: VEnded, End: ExitedRun, Code: in.EndCode, Known: true, Stopped: in.EndStopped} // C2
	case in.BootSpec == "" || in.BootNow == "":
		return Result{Verdict: VRecorded, Why: WhyUnreadable} // C3 cannot tell a reboot from a loss
	case in.BootSpec != in.BootNow:
		return Result{Verdict: VEnded, End: Rebooted} // C3
	}
	switch in.Members { // C4
	case MembersNone:
		return Result{Verdict: VEnded, End: Lost}
	case MembersAlive:
		return Result{Verdict: VRecorded, Why: WhySurvivors}
	default:
		return Result{Verdict: VRecorded, Why: WhyUnreadable}
	}
}

// ProcObs is the process whose pid equals a group id, zombies ignored.
type ProcObs struct {
	Present bool
	Start   string
}

// GroupObs is what the membership check of row C4 reads.
type GroupObs struct {
	// Scope mode: the cgroup is gone, or its populated flag; Unread when
	// cgroup.events could not be read.
	Scope, CgroupGone, Populated, Unread bool
	// Plain mode: the process at the group id and a census of the group
	// (-1 when it failed).
	Leader ProcObs
	Census int
}

// Members is the membership rule of row C4 for a group whose leader had
// the start stamp childStart.
func Members(childStart string, o GroupObs) Membership {
	if o.Scope {
		switch {
		case o.CgroupGone:
			return MembersNone
		case o.Unread:
			return MembersUnknown
		case !o.Populated:
			return MembersNone
		}
		return MembersAlive
	}
	if o.Leader.Present {
		if o.Leader.Start == childStart {
			return MembersAlive
		}
		return MembersNone // the id was reused, so the group was empty before
	}
	switch {
	case o.Census < 0:
		return MembersUnknown
	case o.Census == 0:
		return MembersNone
	default:
		return MembersAlive
	}
}
