package loop

import (
	"slices"
	"strconv"

	"github.com/padmk/portside/internal/supervisor/runview"
)

// This file holds a start from its request until its spawn: the request
// and its ordering, the walk over the prerequisites, the wait for runs
// that must be gone, and the end of a start that fails. The rules are
// the old core's (R-request, R-need, R-advance, R-deadline) on the loop's
// records; its preflight, plans and probes are the executor's part of
// Spawn and the readiness checks.

// Attempt is a start under way, from its request until its run spawns.
// Its callers wait on the server (StartWaiters, ReadyWaiters).
type Attempt struct {
	Trigger Trigger
	// Req is when the start was requested: a prerequisite that went down
	// or failed after it fails the start. Asked is when the user asked:
	// a Stop of a prerequisite after it is final for this start.
	Req, Asked Seq
	// Explicit: a user's Start or Restart asked for the start, or for the
	// dependent it was started for. Only such a start starts a
	// prerequisite that is not wanted (askRefusal).
	Explicit bool
	// Barrier is the restart barrier the start waits behind, nil for
	// none.
	Barrier *Barrier
	// WaitsFor is the prerequisite the start waits for, "" for none;
	// Deadline fails the start after DependencyWait with no progress.
	WaitsFor string
	Deadline EffectID
}

// request is the one way to ask for a start of sv, at req. A live run
// that is not being restarted serves it, and a Stop waiting is
// superseded. Its callers refuse first a start the guard answers busy
// (transition). It returns whether it created an attempt.
func (s *State) request(sv *Server, req Seq, trigger Trigger) bool {
	for _, w := range sv.StopWaiters {
		s.reply(w, Outcome{Kind: Superseded})
	}
	sv.StopWaiters = nil
	sv.Retries, sv.auto, sv.dismiss, sv.saved = 0, false, false, false
	sv.Wanted = true
	if a := sv.Start; a != nil {
		if a.Trigger == TriggerAuto {
			a.Trigger, a.Req, a.Asked = trigger, req, req
		}
		return false
	}
	if s.serves(sv) {
		return false
	}
	sv.Restart = nil
	sv.Start = &Attempt{Trigger: trigger, Req: req, Asked: req}
	return true
}

// serves says sv's run serves a start request: it is spawning or live,
// and no Stop or restart has taken charge of it.
func (s *State) serves(sv *Server) bool {
	r := s.runs[sv.Run]
	return r != nil && !r.Restart && r.Stop == nil && (r.Phase == Live || r.Phase == Spawning)
}

// refusal is why the start a of sv would be refused now by askRefusal
// at the first prerequisite it asks for, "" for none: a caller that can
// still keep a run or answer its own caller checks it first.
func (s *State) refusal(sv *Server, a *Attempt) string {
	chain := s.chain(sv)
	if i, k, _ := s.walk(sv, chain, a); k == needAsk {
		_, why := s.askRefusal(s.current(chain[i]), a)
		return why
	}
	return ""
}

// resume gives a wanted server that has no run, no start and no restart
// due a start: after its run ended while it was wanted, or at the start
// of the daemon. A restart that was due comes back as an automatic one.
// An intent from the state file launches anew only when the daemon
// restores (R5); otherwise it ends. A run found by the inventory keeps
// its server's name until then (R1 or R2 follow its classification).
func (s *State) resume(sv *Server) {
	if !sv.Wanted || sv.Dropped || sv.Start != nil || sv.Restart != nil || sv.Run != "" {
		return
	}
	if sv.saved && !s.restores(sv) {
		sv.Wanted, sv.auto = false, false
		return
	}
	trigger := TriggerRestore
	if sv.auto {
		trigger = TriggerAuto
	}
	sv.auto = false
	req := s.next()
	sv.Start = &Attempt{Trigger: trigger, Req: req, Asked: req}
	if trigger == TriggerAuto && len(sv.StartWaiters)+len(sv.ReadyWaiters) > 0 {
		// A request still waiting takes the restart over, as it would
		// join one under way: from its own time.
		sv.Start.Trigger, sv.Start.Req, sv.Start.Asked, sv.Start.Explicit = TriggerStart, sv.asked, sv.asked, sv.explicit
	}
}

// advance moves every start on until a pass changes nothing: a start
// spawns once nothing blocks it, its intent is durable and every
// prerequisite is ready; it asks a prerequisite that is down for a start,
// and fails when one failed after its request.
func (s *State) advance() bool {
	if !s.serving() || !s.rv.Admitting() {
		return false
	}
	progress := false
	for changed := true; changed; {
		changed = false
		// Every wanted server gets its start before any start reads
		// the others: a prerequisite about to resume is waited for.
		for _, sv := range s.servers {
			s.resume(sv)
		}
		for _, sv := range slices.Clone(s.servers) {
			if sv.Start != nil && s.advanceOne(sv, sv.Start) {
				changed, progress = true, true
			}
		}
	}
	return progress
}

// advanceOne moves one start on; it reports whether the state changed
// beyond its deadline.
func (s *State) advanceOne(sv *Server, a *Attempt) bool {
	gone := func(id RunID) bool { return s.runs[id] == nil }
	held := false
	if b := a.Barrier; b != nil {
		b.Runs = slices.DeleteFunc(b.Runs, gone)
		held = len(b.Runs) > 0
	}
	sv.After = slices.DeleteFunc(sv.After, gone)
	if held || len(sv.After) > 0 || len(s.blockers(sv)) > 0 {
		leaveWait(a)
		return false
	}
	chain := s.chain(sv)
	i, k, msg := s.walk(sv, chain, a)
	switch k {
	case needReady:
		leaveWait(a)
		if x := s.portRun(sv); x != nil {
			if !yields(x) {
				text := "port " + strconv.Itoa(sv.Def.Port) + " is in use by " + x.sv.Def.Name
				s.endAttempt(sv, Outcome{Kind: PortBusy, Err: text}, Blocked, text)
				return true
			}
			return false
		}
		if !s.durable(sv, true) {
			return false
		}
		s.spawn(sv)
		return true
	case needFail:
		s.endAttempt(sv, Outcome{Kind: Failed, Err: msg, Dependency: chain[i]}, Crashed, msg)
		return true
	case needWait:
		s.waitsFor(sv, a, chain[i])
		return false
	case needAsk:
	}
	e := s.current(chain[i])
	if kind, why := s.askRefusal(e, a); kind != 0 {
		leaveWait(a)
		s.endAttempt(sv, Outcome{Kind: kind, Err: why, Dependency: chain[i]}, Stopped, why)
		return true
	}
	s.waitsFor(sv, a, chain[i])
	created := s.request(e, a.Req, TriggerStart)
	if created {
		// Asked for this start: a Stop after this start's request is
		// final for the prerequisite's start too, and an explicit request
		// starts the prerequisite's own chain.
		e.Start.Asked, e.Start.Explicit = a.Asked, a.Explicit
	}
	return created
}

// askRefusal is how and why the start a may not ask for a start of its
// prerequisite e, 0 and "" for none. It is the one place a prerequisite
// is started on behalf of a dependent: a prerequisite that is stopping
// or being renamed answers Busy; one that is stopped (not wanted, and its
// status stopped: the user stopped it, or it never ran) is started only
// for an explicit request (a user's Start or Restart). A task that exited
// or a server that ended on its own is started for any dependent. A
// restarting or starting prerequisite is joined and waited for.
func (s *State) askRefusal(e *Server, a *Attempt) (OutcomeKind, string) {
	switch k := s.transition(e); {
	case k == inStop || k == inRename:
		return Busy, ErrBusy
	case !a.Explicit && !e.Wanted && e.Status == Stopped:
		return Refused, stoppedDep(e.Def.Name)
	}
	return 0, ""
}

// stoppedDep is the reason a start of a dependent that no user asked for
// gets when its prerequisite n is stopped.
func stoppedDep(n string) string {
	return "dependency " + n + " did not become ready: " + n + ": stopped"
}

// spawn is d0: the start becomes a run.
func (s *State) spawn(sv *Server) {
	if a := sv.Start; a != nil && a.Trigger != TriggerAuto {
		sv.trigger = a.Trigger
	}
	sv.Start = nil
	id := s.mint()
	bindReady(sv, id)
	s.runs[id] = &Run{ID: id, Server: sv.Def.Name, Record: sv.ID, sv: sv, Def: sv.Def, Launch: s.launchOf(sv), Phase: Spawning, launch: staging{}}
	sv.Run, sv.Status, sv.Note = id, Starting, ""
	s.feed(runview.Spawn{Lane: runview.Lane{Run: id}, Server: sv.Def.Name, Port: sv.Def.Port, Record: string(sv.ID)})
}

// launchOf is the record, name and port a start of sv holds.
func (s *State) launchOf(sv *Server) Launch {
	return Launch{Record: sv.ID, Name: sv.Def.Name, Port: sv.Def.Port}
}

// endAttempt is the one end of a start before its spawn: o answers its
// callers; a failure sets the status and note, ends the intent and is
// reported for on_crash; a refusal or a busy answer sets them and ends
// the intent only.
func (s *State) endAttempt(sv *Server, o Outcome, status Status, note string) {
	sv.Start = nil
	if o.Kind == Refused || o.Kind == Busy {
		sv.Status, sv.Note, sv.Wanted = status, note, false
	}
	if o.Kind == Failed || o.Kind == PortBusy {
		sv.Status, sv.Note = status, note
		s.markSettled(sv, s.now)
		sv.Fail, sv.FailErr = sv.Settled, o.Err
		sv.Wanted = false
		name, err := sv.Def.Name, o.Err
		s.emit(func(id EffectID) Effect { return StartFailed{ID: id, Server: name, Err: err} })
	}
	s.answerAll(sv, o)
}

// answerAll answers every caller waiting for sv's start with o: the
// starts, and the starts until ready its start has not bound to a run
// yet, which get o as not ready. A ready waiter bound to a run is
// answered by that run (answerReady).
func (s *State) answerAll(sv *Server, o Outcome) {
	for _, w := range sv.StartWaiters {
		s.reply(w, o)
	}
	sv.StartWaiters = nil
	sv.ReadyWaiters = slices.DeleteFunc(sv.ReadyWaiters, func(w ReadyWaiter) bool {
		if w.Run == "" {
			s.reply(w.ID, notReady(o))
		}
		return w.Run == ""
	})
}

// notReady is o as the answer of a start until ready: an end that
// starts no run (a Stop, a removal) is no success there.
func notReady(o Outcome) Outcome {
	switch {
	case o.Kind == Withdrawn && o.Err == "":
		o.Err = ErrStoppedNotReady
	case o.Kind == Removed && o.Err == "":
		o.Err = ErrRemovedNotReady
	}
	return o
}

// answerLeft answers every caller waiting for sv's start with o, the
// ready waiters bound to a run too: the daemon ends before their runs
// decide.
func (s *State) answerLeft(sv *Server, o Outcome) {
	s.answerAll(sv, o)
	for _, w := range sv.ReadyWaiters {
		s.reply(w.ID, notReady(o))
	}
	sv.ReadyWaiters = nil
}

// waitsFor arms the start's deadline; it restarts when the prerequisite
// it waits for changes.
func (s *State) waitsFor(sv *Server, a *Attempt, name string) {
	if a.Deadline != 0 && a.WaitsFor == name {
		return
	}
	a.WaitsFor = name
	a.Deadline = s.arm(DependencyWait, timer{kind: tDependency, sv: sv})
}

// leaveWait ends the start's wait for a prerequisite: its deadline no
// longer applies, and a later wait arms a new one.
func leaveWait(a *Attempt) { a.WaitsFor, a.Deadline = "", 0 }

// DependencyWaitText is DependencyWait as the messages write it.
const DependencyWaitText = "3m0s"

// deadline fails a start that waited DependencyWait for one
// prerequisite.
func (s *State) deadline(sv *Server) {
	a := sv.Start
	e := s.current(a.WaitsFor)
	if e == nil {
		s.endAttempt(sv, Outcome{Kind: Failed, Err: NoteNoFinish}, Crashed, NoteNoFinish)
		return
	}
	why := "waiting for readiness"
	switch {
	case a.Trigger == TriggerAuto && e.Status != Starting && e.Status != Running && e.Status != Stopping:
		why = string(e.Status)
		if e.Note != "" {
			why += ": " + e.Note
		}
	case e.Note != "":
		why = e.Note
	case s.prerequisiteTask(e):
		why = "still running"
	}
	msg := "dependency " + e.Def.Name + " did not become ready: " + e.Def.Name + ": not ready after " +
		DependencyWaitText + ": " + why
	s.endAttempt(sv, Outcome{Kind: Failed, Err: msg, Dependency: e.Def.Name}, Crashed, msg)
}

// blockers are the runs that must be released before sv spawns: every
// run of its name, its own and a dropped namesake's.
func (s *State) blockers(sv *Server) []*Run {
	var out []*Run
	for _, id := range s.runIDs() {
		if r := s.runs[id]; r.sv == sv || r.Server == sv.Def.Name {
			out = append(out, r)
		}
	}
	return out
}

// portRun is a run of another record on sv's port, nil for none.
func (s *State) portRun(sv *Server) *Run {
	if sv.Def.Port == 0 {
		return nil
	}
	for _, id := range s.runIDs() {
		if r := s.runs[id]; r.sv != sv && r.Def.Port == sv.Def.Port {
			return r
		}
	}
	return nil
}

// yields says r, on a port a start needs, is going away: its record does
// not want it, or it is stopping or ended. A wanted live run keeps the
// port, and the start fails blocked.
func yields(r *Run) bool {
	x := r.sv
	return !x.Wanted || x.Dropped || x.Run != r.ID || r.Stop != nil || r.Phase == Ended || r.Phase == Applied
}

// live says e's run is spawning, running or ending (its end not applied
// yet).
func (s *State) live(e *Server) bool {
	r := s.runs[e.Run]
	return r != nil && r.Phase != Applied
}

// prerequisiteTask uses the launch kind while the dependency needs
// the current run. A pending replacement uses the next definition.
func (s *State) prerequisiteTask(e *Server) bool {
	if r := s.runs[e.Run]; e.Start == nil && r != nil && r.Phase != Applied {
		return r.Def.Task
	}
	return e.Def.Task
}

func (s *State) active(e *Server) bool { return s.live(e) || e.Start != nil }

// resumes says e is wanted and its run, stopped with no restart due, is
// applied: its start follows the run's release (resume).
func (s *State) resumes(e *Server) bool {
	r := s.runs[e.Run]
	return r != nil && r.Phase == Applied && e.Wanted && !e.Dropped && e.Restart == nil
}

type taskResult uint8

const (
	taskDone taskResult = iota
	taskPending
	taskFailed
)

// taskState is what a task's runs since `since` say.
func (s *State) taskState(e *Server, since Seq) taskResult {
	switch {
	case since != 0 && e.Done > since && e.Done == e.Exit && e.Fail < e.Done && !s.active(e):
		// A run that exited 0 after the request is the latest one, no
		// start failed after it and no newer one runs.
		return taskDone
	case s.active(e), s.resumes(e):
		return taskPending
	}
	fresh := since == 0 || e.Settled > since
	switch {
	case fresh && taskSucceeded(e):
		return taskDone
	case fresh && e.Status == Crashed && e.Restart != nil:
		return taskPending
	case fresh && e.Status != Stopped:
		return taskFailed
	case e.Restart != nil:
		return taskPending
	}
	return taskFailed
}

type needKind uint8

const (
	needReady needKind = iota
	needWait
	needAsk
	needFail
)

// need is what the start a needs of the prerequisite n now; the message
// is set for needFail.
func (s *State) need(n string, a *Attempt) (needKind, string) {
	auto := a.Trigger == TriggerAuto
	req := a.Req
	e := s.current(n)
	if e == nil {
		return needFail, "dependency " + n + " failed: unknown server"
	}
	failed := "dependency " + n + " failed: "
	notReady := "dependency " + n + " did not become ready: " + n + ": "
	// A Stop asked before the request does not fail it: the request asks
	// for a start after the Stop. A Stop asked after it is final for it.
	stoppedBefore := !auto && e.Stopped != 0 && e.Stopped < a.Asked
	if s.prerequisiteTask(e) {
		since := req
		if auto {
			since = 0
		}
		switch s.taskState(e, since) {
		case taskDone:
			return needReady, ""
		case taskPending:
			return needWait, ""
		case taskFailed:
		}
		switch {
		case auto:
			return needWait, ""
		case e.Status == Stopped && stoppedBefore:
			return needAsk, ""
		case e.Settled > req, e.Stopped > a.Asked:
			why := string(e.Status)
			if e.Fail > req {
				why = e.FailErr
			} else if e.Note != "" {
				why = e.Note
			}
			return needFail, failed + why
		}
		return needAsk, ""
	}
	r := s.runs[e.Run]
	if e.Start != nil || r != nil && r.Phase == Ended || s.resumes(e) {
		return needWait, ""
	}
	if r != nil && r.Phase != Applied {
		switch {
		case r.Stop != nil && stoppedBefore:
			return needAsk, ""
		case r.Stop != nil || !r.Ready || !r.checked && r.Lost == "":
			return needWait, ""
		case r.Lost == "" && running(r):
			return needReady, ""
		case r.Lost == "":
			// No current status shows its child running: its session is
			// re-proven, or its end is on the way.
			return needWait, ""
		case auto:
			return needWait, ""
		}
		return needFail, notReady + r.Lost
	}
	switch {
	case auto:
		return needWait, ""
	case e.Status == Stopped && stoppedBefore:
		return needAsk, ""
	case e.Settled > req && e.Fail > req:
		return needFail, failed + e.FailErr
	case e.Settled > req && e.Note != "":
		return needFail, notReady + e.Note
	case e.Settled > req, e.Stopped > a.Asked:
		return needFail, notReady + string(e.Status)
	}
	return needAsk, ""
}

// walk evaluates need over chain in order and returns the index of the
// first name that is not ready with its need, or len(chain) and
// needReady. An automatic restart needs the state of only the tasks among
// sv's direct prerequisites.
func (s *State) walk(sv *Server, chain []string, a *Attempt) (int, needKind, string) {
	for i, n := range chain {
		if e := s.current(n); a.Trigger == TriggerAuto && e != nil && s.prerequisiteTask(e) && !slices.Contains(sv.Def.DependsOn, n) {
			continue
		}
		if k, msg := s.need(n, a); k != needReady {
			return i, k, msg
		}
	}
	return len(chain), needReady, ""
}

// chain is the names sv depends on, also through them, in the order a
// start asks for them: depth-first post-order, each name once.
func (s *State) chain(sv *Server) []string {
	var out []string
	seen := map[string]bool{sv.Def.Name: true}
	var visit func(string)
	visit = func(n string) {
		if seen[n] {
			return
		}
		seen[n] = true
		if e := s.current(n); e != nil {
			for _, d := range e.Def.DependsOn {
				visit(d)
			}
		}
		out = append(out, n)
	}
	skip := s.skipped(sv)
	for _, d := range sv.Def.DependsOn {
		if !slices.Contains(skip, d) {
			visit(d)
		}
	}
	return out
}

// skipped is the names of a temporary copy's frozen DependsOn that its
// start skips: those no record has, when its origin's current definition
// depends on nothing the copy does not (its origin dropped them too). An
// absent name is not skipped while the origin depends on something the
// copy lacks, as after a rename of the prerequisite: the start fails on
// it instead of going ahead without a run of it.
func (s *State) skipped(sv *Server) []string {
	o := s.current(sv.Origin)
	if sv.Origin == "" || o == nil {
		return nil
	}
	for _, d := range o.Def.DependsOn {
		if !slices.Contains(sv.Def.DependsOn, d) {
			return nil
		}
	}
	var out []string
	for _, d := range sv.Def.DependsOn {
		if s.current(d) == nil {
			out = append(out, d)
		}
	}
	return out
}
