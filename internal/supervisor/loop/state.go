package loop

import (
	"slices"
	"strconv"
	"strings"

	"github.com/padmk/portside/internal/shim/core"
	"github.com/padmk/portside/internal/supervisor/runview"
)

// State is everything the loop owns. Only Step and New change it.
type State struct {
	cfg     Config
	applied AppliedConfig
	servers []*Server
	runs    map[RunID]*Run
	// rv is the run view: run directories, names, ports, sessions and
	// settlement receipts.
	rv runview.Daemon
	// ledger holds the exit ledger: 0 for a key loaded from disk,
	// unsaved until a save carries the key, else the revision of the
	// first save that carried it. A key is certified once that revision
	// is committed.
	ledger map[RunID]Rev
	save   saves
	// out holds every outstanding effect; writing the frame write of each
	// connection and written the highest signal number handed to it.
	out     map[EffectID]Effect
	writing map[uint64]EffectID
	written map[uint64]uint64
	// timers are the purposes of outstanding Arms; rvArmed the run
	// view's armed timers already handed out.
	timers  map[EffectID]timer
	rvArmed map[runview.Event]bool
	shut    *shutdown
	closing *closing
	closed  bool
	// queue holds the events for the run view not yet stepped.
	queue []runview.Event
	// accepting are the start waiters the current step admitted that
	// acceptAdmitted may answer at its end.
	accepting []admission
	// o is the current step's output.
	o                    Out
	nextID, nextGen, run uint64
	// recordSeq numbers the record ids minted so far ("r<n>").
	recordSeq uint64
	// seq is the logical clock of requests and ends.
	seq uint64
	// now is the host's time of the event being stepped (Unix nanoseconds).
	now int64
}

// Server is one record: a configured server, a temporary copy of one
// (Origin set), or a dropped record that only waits for its runs to be
// released.
type Server struct {
	// ID names this record's lifetime.
	ID  RecordID
	Def ServerDef
	// Origin is the configured server a temporary copy copies, "" for a
	// configured server.
	Origin string
	// Dropped marks a record a reload or a dismiss removed: its name no
	// longer resolves to it, it wants nothing, and it is deleted once no
	// run of it is left.
	Dropped bool
	// Wanted is the user's intent: a start sets it, a Stop clears it, an
	// end with no restart due clears it.
	Wanted bool
	Status Status
	Note   string
	// Retries counts the automatic restarts of the current round;
	// Crashes the applied runs that crashed.
	Retries, Crashes int
	// Restart is an automatic restart due, nil for none.
	Restart *restart
	// Start is the start under way, from its request until its spawn;
	// nil for none.
	Start *Attempt
	// Run is the run holding the server's name, "" for none.
	Run RunID
	// After are the runs of dropped records, of any name, that were held
	// when a reload added this record: no run of it spawns before they
	// are released, so a rename never runs both commands (D52).
	After []RunID
	// StartWaiters wait for the spawned run's session, ReadyWaiters for
	// the readiness of the run their request admitted, StopWaiters for
	// the Stop.
	StartWaiters, StopWaiters []WaiterID
	ReadyWaiters              []ReadyWaiter
	// The times of the latest end (Settled), exit (Exit), success of a
	// task (Done), failed start (Fail, with FailErr) and Stop (Stopped).
	Settled, Exit, Done, Fail, Stopped Seq
	FailErr                            string
	// LastExit is the record's latest exit, from the run that ended last.
	LastExit ExitFact
	// Hooks and Schedule are what hook rounds and schedules left durable.
	Hooks    HookState
	Schedule ScheduleState
	// SettledAt and DoneAt are the times of the latest end and of the latest
	// success, Unix nanoseconds; opaque is a copy's definition as the shell
	// admitted it.
	SettledAt, DoneAt int64
	opaque            string
	// dismiss marks a copy that goes once no run of it is left: a
	// dismissed one, or one an earlier boot left whose run the inventory
	// found. It stays addressable until then.
	dismiss bool
	// auto says a restored intent is a restart that was due; saved says
	// the intent comes from the state file, not from a request to this
	// daemon; asked is when the latest start request with a waiter was
	// asked, and explicit whether a user asked it, which a restart that
	// request waits on carries (resume).
	auto, saved, explicit bool
	asked                 Seq
	// trigger is what asked for the latest start that spawned.
	trigger Trigger
}

type restart struct {
	// Timer is the backoff, 0 once it fired or while shutting down.
	Timer EffectID
}

// Seq is a point in the loop's logical time (State.seq).
type Seq uint64

// Phase is where a run is.
type Phase uint8

const (
	// Spawning: staging, publishing, forking or awaiting the initial
	// verdict on the shim's session.
	Spawning Phase = iota + 1
	// Live: published, held or recorded by the run view.
	Live
	// Ended: the run view offered the end; its ledger key waits to be
	// certified.
	Ended
	// Applied: ExitApplied went to the run view; the run waits for its
	// release.
	Applied
)

// Run is the loop's record of one run directory, from its spawn or its
// introduction by the inventory until cleanup or settlement releases it.
type Run struct {
	ID     RunID
	Server string
	// Record is the record the run was spawned for, or the one its spec
	// names; it never changes.
	Record RecordID
	// sv is the record the run belongs to, also once it was dropped.
	sv    *Server
	Phase Phase
	// Def is the definition the run was started from (the record's at
	// the inventory).
	Def ServerDef
	// Stale: a reload changed the definition it was started from.
	// Restart: it is stopped for a start that follows (a Restart, a watch
	// restart, a stale definition); its server keeps its intent.
	Stale, Restart bool
	// Ready latches the run view's readiness (F2); Lost is why a ready
	// run stopped answering, "" while it answers.
	Ready bool
	Lost  string
	// matched: a ready check was passed on, so a later failed one is a
	// loss even before the latch; checked: a check of this daemon found
	// it ready (F2 alone says it was once).
	matched, checked bool
	// Memory is the note of a memory_limit stop.
	Memory string
	// failure is why the start that spawned the run failed, which answers
	// the ready waiters bound to it; zero for none.
	failure Outcome
	// Held says the run view holds a proven session; Snap is its last
	// status; seen says this daemon held it with its child running.
	Held, seen bool
	Snap       core.Status
	// Written is the highest rung handed to the shim, and Confirmed the
	// highest one the shim confirmed with an ack.
	Written, Confirmed core.Sig
	Stop               *StopLadder
	// Exit is the run's end; Crash is T4's verdict (on_crash fires).
	Exit  runview.Evidence
	Crash bool
	// awaitingProof stays set through a silent first dial until the
	// first proven session of a fork this daemon dispatched.
	awaitingProof bool
}

// StopLadder is one stop generation of a run: SIGINT, SIGTERM, SIGKILL,
// each after the previous one's wait, until the absolute deadline.
type StopLadder struct {
	Gen uint64
	// Sig is the rung asked last, 0 before the first. Out says it went to
	// the run view and its Signalled has not come back.
	Sig core.Sig
	Out bool
	// Grace is the wait after a delivered rung, 0 for none.
	Grace    EffectID
	Deadline EffectID
	// Expired: the deadline passed; nothing more is sent.
	Expired bool
}

type timerKind uint8

const (
	tRunView timerKind = iota + 1
	tBackoff
	tGrace
	tStopDeadline
	tShutdown
	tClose
	tSaveRetry
	tDependency
)

type timer struct {
	kind timerKind
	sv   *Server
	run  RunID
	gen  uint64
	rv   runview.Event
}

type stage uint8

const (
	draining stage = iota + 1 // Stops under way finish, until the deadline
	sealing                   // the final save is out or about to go
	sealed                    // the final save answered
)

type shutdown struct {
	Waiter   WaiterID
	All      bool
	Stage    stage
	Deadline EffectID
	// Resolved: every waiter was answered (final save or deadline).
	Resolved bool
}

type closing struct {
	Waiter   WaiterID
	Deadline EffectID
	// Answered: the waiters were answered; the loop still drains.
	Answered bool
}

// unsaved marks a ledger key no save has carried yet.
const unsaved = ^Rev(0)

// New returns the State of a daemon that holds daemon.lock, has swept the
// run directories and read them (found) and state.json (img, nil when
// missing or unreadable). The inventory enters the run view first; only
// then does the loop decide what to restore.
func New(cfg Config, img *Image, found []runview.Found) (*State, Out) {
	s := &State{
		cfg:     cfg,
		applied: AppliedConfig{Gen: 1, Global: cfg.Global, Rev: cfg.Rev, Err: cfg.Err},
		runs:    map[RunID]*Run{},
		ledger:  map[RunID]Rev{},
		out:     map[EffectID]Effect{},
		writing: map[uint64]EffectID{},
		written: map[uint64]uint64{},
		timers:  map[EffectID]timer{},
		rvArmed: map[runview.Event]bool{},
	}
	s.recordSeq = reserveRecords(img, found)
	for _, def := range cfg.Servers {
		s.servers = append(s.servers, &Server{ID: s.recordOf(img, def.Name), Def: def.clone(), Status: Stopped})
	}
	// The file read is the committed record until the first save, which
	// goes out whenever the state differs from it: a name it wants that
	// is no longer configured is dropped from the file too.
	if img != nil {
		s.save.committed = img.clone()
		s.load(s.save.committed, found)
	}
	s.save.lastEmitted = s.save.committed
	for _, sv := range s.servers {
		if !sv.Wanted || !s.restores(sv) {
			// Not wanted, or wanted only until its found run ends (see
			// resume), is a Stop asked before every request of this
			// daemon: final for none of them.
			sv.Stopped = s.next()
		}
	}
	s.inventory(found)
	s.settle()
	return s, s.take()
}

// load takes what the previous daemon saved. A temporary copy comes back
// only under the same boot and not dismissed, or when the inventory found
// a run of its record (R6), and then without its intent until that run is
// released.
func (s *State) load(img Image, found []runview.Found) {
	for _, c := range img.Copies {
		o := s.current(c.Origin)
		same := img.Boot != "" && img.Boot == s.cfg.Boot && !c.Dismissed
		if o == nil || o.Origin != "" || s.current(c.Def.Name) != nil ||
			!same && !slices.ContainsFunc(found, func(f runview.Found) bool { return f.Record == string(c.ID) }) {
			continue
		}
		s.servers = append(s.servers, &Server{ID: c.ID, Def: c.Def.clone(), Origin: c.Origin, Status: Stopped, Wanted: same && c.Wanted, dismiss: !same, opaque: c.Opaque})
	}
	s.reorder(nil)
	for _, e := range img.Servers {
		if sv := s.byID(e.ID); sv != nil {
			sv.Status, sv.Note, sv.Retries, sv.Crashes = e.Status, e.Note, e.Retries, e.Crashes
			sv.LastExit, sv.Hooks, sv.Schedule = e.LastExit, e.Hooks, e.Schedule
			sv.SettledAt, sv.DoneAt, sv.trigger = e.SettledAt, e.DoneAt, e.Trigger
			if e.Done {
				// The success counts for an automatic restart, which
				// needs no fresh run of a task.
				sv.Settled = s.next()
				sv.Exit, sv.Done = sv.Settled, sv.Settled
			}
			if e.RestartPending && (sv.Origin == "" || sv.Wanted) {
				sv.Wanted, sv.auto = true, true
			}
		}
	}
	for _, id := range img.Wanted {
		if sv := s.byID(id); sv != nil && sv.Origin == "" {
			sv.Wanted = true
		}
	}
	for _, sv := range s.servers {
		sv.saved = sv.Wanted
	}
	for _, id := range img.Applied {
		s.ledger[id] = 0
	}
}

// inventory hands the swept directories to the run view, which
// introduces each as Recorded and probes it.
func (s *State) inventory(found []runview.Found) {
	s.feed(runview.Inventoried{Found: found})
	s.drain()
	// Recorded has introduced each run. Its exit and readiness belong
	// to the command that actually ran, as they do across a reload.
	for _, f := range found {
		if r := s.runs[f.ID]; r != nil && f.SpecOK {
			r.Def.Task = f.Task
		}
	}
}

// restores says a new daemon launches sv afresh for its saved intent:
// the config restores and sv is enabled. Attaching a live run needs
// neither.
func (s *State) restores(sv *Server) bool {
	return s.cfg.Restore && sv.Def.Enabled
}

// current is the record a name resolves to: never a dropped one.
func (s *State) current(name string) *Server {
	for _, sv := range s.servers {
		if !sv.Dropped && sv.Def.Name == name {
			return sv
		}
	}
	return nil
}

// markSettled records that sv ended or failed now (logical time), at (Unix
// nanoseconds).
func (s *State) markSettled(sv *Server, at int64) {
	sv.Settled, sv.SettledAt = s.next(), at
}

// endedAt is the time of a run's end: the shim's from its end.json, or
// for a run that left none the time the loop saw it end.
func (s *State) endedAt(ev runview.Evidence) int64 {
	if ev.At != 0 {
		return ev.At
	}
	return s.now
}

// next advances the logical clock.
func (s *State) next() Seq {
	s.seq++
	return Seq(s.seq)
}

// mint returns a new run id.
func (s *State) mint() RunID {
	s.run++
	return s.cfg.Epoch + "-" + strconv.FormatUint(s.run, 10)
}

// serving says new work may start: no shutdown, no Close.
func (s *State) serving() bool { return s.shut == nil && s.closing == nil && !s.closed }

// sealedOrClosing says nothing may be signalled any more.
func (s *State) sealedOrClosing() bool {
	return s.closing != nil || s.closed || (s.shut != nil && s.shut.Stage != draining)
}

// View is a record as clients read it: plain values, so changing one
// changes nothing.
type View struct {
	// ID is the record's id; Name the name it resolves to.
	ID             RecordID
	Name           string
	Origin         string
	Dropped        bool
	Wanted         bool
	Status         Status
	Note           string
	Retries        int
	Crashes        int
	RestartPending bool
	// Starting: a start is under way; WaitsFor names the prerequisite it
	// waits for.
	Starting bool
	WaitsFor string
	Run      RunID
	// Ready: the run serves its dependents now, ready and read running
	// with no stop under way.
	Ready bool
	// CanStart, CanStop and CanRestart are the requests worth offering
	// now: the guard takes them and they have something to do (canStart,
	// canStop, canRestart).
	CanStart, CanStop, CanRestart bool
	// Done: a task whose latest end was a success. Settled and DoneAt are
	// the logical times of the latest end and of the latest success.
	Done              bool
	SettledAt, DoneAt int64
	// Round is the trigger of the round of runs the record is in.
	Round Trigger
	// Definition is a copy's opaque definition, nil for a configured server.
	Definition string
	// LastExit is the record's latest exit.
	LastExit ExitFact
	Hooks    HookState
	Schedule ScheduleState
}

// Applied is the configuration the loop applies, for the snapshot.
func (s *State) Applied() AppliedConfig { return s.applied }

// Views returns every record's view in display order: configured
// servers in config order, each followed by its copies by name, then
// dropped records.
func (s *State) Views() []View {
	out := make([]View, 0, len(s.servers))
	for _, sv := range s.servers {
		v := View{ID: sv.ID, Name: sv.Def.Name, Origin: sv.Origin, Dropped: sv.Dropped, Wanted: sv.Wanted, Status: sv.Status,
			Note: sv.Note, Retries: sv.Retries, Crashes: sv.Crashes, RestartPending: sv.Restart != nil, Run: sv.Run,
			LastExit: sv.LastExit, Hooks: sv.Hooks, Schedule: sv.Schedule}
		v.Done = taskSucceeded(sv)
		v.CanStart, v.CanStop, v.CanRestart = s.canStart(sv), s.canStop(sv), s.canRestart(sv)
		v.SettledAt, v.DoneAt, v.Round, v.Definition = sv.SettledAt, sv.DoneAt, sv.trigger, sv.opaque
		if sv.Start != nil {
			v.Starting, v.WaitsFor = true, sv.Start.WaitsFor
		}
		if r := s.runs[sv.Run]; r != nil {
			v.Ready = r.Stop == nil && serves(r) && running(r)
		}
		out = append(out, v)
	}
	return out
}

// Run returns a copy of the run with id.
func (s *State) Run(id RunID) (Run, bool) {
	r := s.runs[id]
	if r == nil {
		return Run{}, false
	}
	c := *r
	c.Def = r.Def.clone()
	if r.Stop != nil {
		st := *r.Stop
		c.Stop = &st
	}
	return c, true
}

// Outstanding is the number of effects not answered yet, timers left out.
func (s *State) Outstanding() int {
	n := 0
	for _, e := range s.out {
		if _, ok := e.(Arm); !ok {
			n++
		}
	}
	return n
}

// Closed says Close has finished.
func (s *State) Closed() bool { return s.closed }

// reserveRecords is the record number the next minted id follows: past the
// image's counter and past every id the image and the inventory name.
func reserveRecords(img *Image, found []runview.Found) uint64 {
	var seq uint64
	reserve := func(id RecordID) {
		if n, ok := recordNumber(id); ok && n > seq {
			seq = n
		}
	}
	if img != nil {
		seq = img.NextRecord
		for _, id := range img.Wanted {
			reserve(id)
		}
		for _, e := range img.Servers {
			reserve(e.ID)
		}
		for _, c := range img.Copies {
			reserve(c.ID)
		}
	}
	for _, f := range found {
		reserve(RecordID(f.Record))
	}
	return seq
}

// recordNumber is n of an id "r<n>", false for any other id.
func recordNumber(id RecordID) (uint64, bool) {
	digits, ok := strings.CutPrefix(string(id), "r")
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseUint(digits, 10, 64)
	return n, err == nil
}

// mintRecord returns a record id no record of this state directory has.
func (s *State) mintRecord() RecordID {
	s.recordSeq++
	return RecordID("r" + strconv.FormatUint(s.recordSeq, 10))
}

// recordOf is the id a configured server named name has in the image, or a
// new one when the image has none for it. The image's entry of a temporary
// copy with that name is not the configured server's: its id is the copy's.
func (s *State) recordOf(img *Image, name string) RecordID {
	if img != nil {
		if i := slices.IndexFunc(img.Servers, func(e ImageServer) bool {
			return e.Name == name && e.ID != "" && !isCopyID(*img, e.ID)
		}); i >= 0 {
			return img.Servers[i].ID
		}
	}
	return s.mintRecord()
}

// isCopyID says the image's temporary copy has record id.
func isCopyID(img Image, id RecordID) bool {
	return slices.ContainsFunc(img.Copies, func(c ImageCopy) bool { return c.ID == id })
}

// byID is the record with id that is not dropped, nil for none.
func (s *State) byID(id RecordID) *Server {
	for _, sv := range s.servers {
		if !sv.Dropped && sv.ID == id {
			return sv
		}
	}
	return nil
}
