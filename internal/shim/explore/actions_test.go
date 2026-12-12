package explore

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/padmk/portside/internal/shim/core"
	rv "github.com/padmk/portside/internal/supervisor/runview"
)

type actKind uint8

const (
	aShimEffect actKind = iota + 1
	aShimResult
	aShimAccept
	aShimRead
	aShimObserve
	aShimPump
	aOutput
	aDaemonEffect
	aDaemonResult
	aDaemonFrame
	aChildExited
	aReadyMatched
	aHangup
	aDeliver
	// The fair lifecycle core.
	aApply
	aEscalate
	aFinalSave
	// Timers.
	aDaemonTimer
	aStopTimeout
	aShimRecount
	aServiceStart
	// Requests, and the core's messages the adversary sends.
	aSpawn
	aCancel
	aSignal
	aDetach
	aStopAll
	aExplicitStart
	aReload
	aSecondStart
	// Kernel events.
	aLeaderExit
	aFork
	aForkHandler
	aHandle
	aLeave
	aMemberDie
	// Faults.
	aSigStop
	aSigCont
	aSpecBad
	aStray
	aReset
	aStall
	aTear
	aReadErr
	aForkKill
	// Crashes.
	aCrashDaemon
	aCrashShim
	aCrashAll
	aReboot
)

var actNames = map[actKind]string{
	aShimEffect: "shim effect", aShimResult: "shim gets result", aShimAccept: "shim accept", aShimRead: "shim read", aShimObserve: "shim sees leader end",
	aShimPump: "shim copies output to the log", aOutput: "process writes output", aDaemonEffect: "daemon effect",
	aDaemonResult: "daemon gets result", aDaemonFrame: "daemon reads", aChildExited: "daemon sees shim exit",
	aReadyMatched: "ready_log matches", aHangup: "SIGHUP reaches session", aDeliver: "CLI request reaches daemon",
	aApply: "core applies the exit", aEscalate: "core escalates", aFinalSave: "core's final save and exit",
	aDaemonTimer: "timer", aStopTimeout: "stop-all deadline", aShimRecount: "shim recount",
	aServiceStart: "service starts daemon",
	aSpawn:        "core spawns", aCancel: "core cancels", aSignal: "core signals", aDetach: "daemon stop", aStopAll: "daemon stop --all",
	aExplicitStart: "explicit daemon start", aReload: "reload", aSecondStart: "second daemon start",
	aLeaderExit: "leader exits 1", aFork: "fork", aForkHandler: "fork a member that handles signals",
	aHandle: "leader handles SIGHUP, SIGINT and SIGTERM", aLeave: "member leaves group", aMemberDie: "member dies",
	aSigStop: "SIGSTOP shim", aSigCont: "SIGCONT shim", aSpecBad: "spec.json unreadable",
	aStray: "a stray client sends SIGKILL without hello",
	aReset: "connection reset", aStall: "a frame to the shim is cut short",
	aTear: "a frame to the daemon is cut short and the shim gives up the connection", aReadErr: "next read fails",
	aForkKill:    "a member forks during the next scope sweep",
	aCrashDaemon: "crash daemon", aCrashShim: "crash shim", aCrashAll: "crash all", aReboot: "reboot",
}

type cost uint8

const (
	free cost = iota
	costReq
	costKernel
	costFault
	costCrash
)

type action struct {
	Kind  actKind
	Pid   int // the actor or process
	Lane  string
	Arg   string
	Fail  bool // a durable write fails before it takes effect
	Sync  bool // a rename or create takes effect but its directory sync fails
	Sig   core.Sig
	Timer rv.Event
	Cost  cost
}

func (a action) String() string {
	s := actNames[a.Kind]
	if a.Pid != 0 {
		s += " pid " + strconv.Itoa(a.Pid)
	}
	if a.Arg != "" {
		s += " " + a.Arg
	}
	if a.Sig != 0 {
		s += fmt.Sprintf(" sig %d", a.Sig)
	}
	if a.Timer != nil {
		s += fmt.Sprintf(" %T%+v", a.Timer, a.Timer)
	}
	if a.Fail {
		s += " (write fails)"
	}
	if a.Sync {
		s += " (sync fails)"
	}
	return s
}

func (w *world) can(c cost) bool {
	switch c {
	case costReq:
		return w.Left.Req > 0
	case costKernel:
		return w.Left.Kernel > 0
	case costFault:
		return w.Left.Fault > 0
	case costCrash:
		return w.Left.Crash > 0
	case free:
	}
	return true
}

func (w *world) spend(c cost) {
	switch c {
	case costReq:
		w.Left.Req--
	case costKernel:
		w.Left.Kernel--
	case costFault:
		w.Left.Fault--
	case costCrash:
		w.Left.Crash--
	case free:
	}
}

// split is an effect whose result reaches the daemon as a step of its own,
// so other lanes run between the effect and its result.
func split(e rv.Effect) bool {
	switch e.(type) {
	case rv.Publish, rv.Launch, rv.CreateReady, rv.CreateSettled:
		return true
	}
	return false
}

// enumerate lists every action of w in a fixed order: the fair actions
// first (non-timer, then timers), then requests, kernel events, faults
// and crashes.
func (w *world) enumerate(t *topo) []action {
	var out []action
	add := func(a action) {
		if w.can(a.Cost) {
			out = append(out, a)
		}
	}
	for _, s := range w.Shims {
		if s.Stopped {
			continue
		}
		if s.Result != nil {
			add(action{Kind: aShimResult, Pid: s.Pid})
			continue
		}
		if len(s.Queue) > 0 {
			add(action{Kind: aShimEffect, Pid: s.Pid})
			switch s.Queue[0].(type) {
			case core.WriteChild, core.WriteEnd:
				add(action{Kind: aShimEffect, Pid: s.Pid, Fail: true, Cost: costFault})
			}
			continue
		}
		c := s.Core
		if c.Accepting() && w.pending(s.Run) != nil {
			add(action{Kind: aShimAccept, Pid: s.Pid})
		}
		if cn := w.conn(c.Conn); c.Reading() && cn != nil && (len(cn.ToShim) > 0 && !cn.Stalled || cn.DaemonClosed || cn.Reset || cn.Torn) {
			add(action{Kind: aShimRead, Pid: s.Pid})
		}
		if l := w.leaderOf(s.Run); c.Phase == core.Running && l != nil && l.Zombie {
			add(action{Kind: aShimObserve, Pid: s.Pid})
		}
		if s.Buf > 0 && (c.Phase == core.Running || c.Phase == core.Exited) {
			add(action{Kind: aShimPump, Pid: s.Pid})
		}
	}
	for _, p := range w.Procs {
		if (p.Kind == pLeader || p.Kind == pMember) && p.Released && !p.Zombie && !p.Printed && w.shimOf(p.Run) != nil {
			add(action{Kind: aOutput, Pid: p.Pid})
		}
	}
	for _, d := range w.Daemons {
		if d.Boot < bootUp && !(d.Boot == bootLock && d.Printer && w.DaemonLock != 0) { // the CLI waits for the lock
			add(action{Kind: aDaemonEffect, Pid: d.Pid})
		}
		var lanes []string
		for _, p := range d.Pending {
			lanes = append(lanes, p.Lane)
			add(action{Kind: aDaemonResult, Pid: d.Pid, Lane: p.Lane})
		}
		for _, e := range d.Queue {
			lane := rv.RunOf(e)
			if slices.Contains(lanes, lane) {
				continue
			}
			lanes = append(lanes, lane)
			add(action{Kind: aDaemonEffect, Pid: d.Pid, Lane: lane})
			switch e.(type) {
			case rv.StageDir, rv.Launch, rv.CreateReady, rv.Remove:
				add(action{Kind: aDaemonEffect, Pid: d.Pid, Lane: lane, Fail: true, Cost: costFault})
			case rv.Publish, rv.CreateSettled:
				add(action{Kind: aDaemonEffect, Pid: d.Pid, Lane: lane, Fail: true, Cost: costFault})
				add(action{Kind: aDaemonEffect, Pid: d.Pid, Lane: lane, Sync: true, Cost: costFault})
			}
		}
		for _, r := range d.Core.Runs {
			if cn := w.conn(r.Conn()); cn != nil && (len(cn.ToDaemon) > 0 || (cn.ShimClosed || cn.Reset || cn.Torn) && !cn.DaemonClosed) {
				add(action{Kind: aDaemonFrame, Pid: d.Pid, Arg: r.ID})
			}
			if r.Kind == rv.Launched && w.shimOf(r.ID) == nil {
				add(action{Kind: aChildExited, Pid: d.Pid, Arg: r.ID})
			}
			if w.readyMatch(&d, r) {
				add(action{Kind: aReadyMatched, Pid: d.Pid, Arg: r.ID})
			}
		}
	}
	if slices.ContainsFunc(w.Procs, func(p proc) bool { return p.Hup }) {
		add(action{Kind: aHangup})
	}
	if d := w.lockHolder(); d != nil && (w.AskDetach || w.askAll(d.Pid)) {
		add(action{Kind: aDeliver})
	}
	for _, d := range w.Daemons {
		w.fairCore(&d, add)
	}
	// Timers: free when nothing else can run (time passes in an idle
	// system); before that, a timeout racing work is the adversary's
	// (section 11.2: a lost or delayed reply, an early start timeout).
	timerCost := free
	if slices.ContainsFunc(out, func(a action) bool { return a.Cost == free && !a.Fail && !a.Sync }) {
		timerCost = costFault
	}
	for _, s := range w.Shims {
		if s.Stopped || len(s.Queue) > 0 || s.Result != nil {
			continue
		}
		if s.Core.WantsRecount() {
			add(action{Kind: aShimRecount, Pid: s.Pid, Cost: timerCost})
		}
	}
	for _, d := range w.Daemons {
		for _, ev := range d.Core.Timers() {
			add(action{Kind: aDaemonTimer, Pid: d.Pid, Timer: ev, Cost: timerCost})
		}
		if d.Boot == bootUp && d.Core.Mode == rv.StopAll {
			add(action{Kind: aStopTimeout, Pid: d.Pid, Cost: timerCost})
		}
	}
	if !w.hasDaemon() {
		add(action{Kind: aServiceStart, Cost: timerCost})
	}
	// Requests, and the core's messages.
	if d := w.serving(); d != nil {
		for _, s := range w.Config {
			add(action{Kind: aSpawn, Pid: d.Pid, Arg: s.Name, Cost: costReq})
		}
	}
	for _, d := range w.Daemons {
		for _, r := range d.Life.Runs {
			if r.Spawning {
				add(action{Kind: aCancel, Pid: d.Pid, Arg: r.ID, Cost: costReq})
			}
			if r.Held && r.Asked == 0 {
				// The fake kernel treats SIGTERM as SIGINT.
				for _, sig := range []core.Sig{core.SigInt, core.SigKill} {
					add(action{Kind: aSignal, Pid: d.Pid, Arg: r.ID, Sig: sig, Cost: costReq})
				}
			}
		}
	}
	add(action{Kind: aDetach, Cost: costReq})
	if !w.hasPrinter() {
		add(action{Kind: aStopAll, Cost: costReq})
	}
	add(action{Kind: aExplicitStart, Cost: costReq})
	if t.Reload != nil && !w.Reloaded {
		add(action{Kind: aReload, Cost: costReq})
	}
	if w.hasDaemon() {
		add(action{Kind: aSecondStart, Cost: costReq})
	}
	// Kernel events.
	for _, p := range w.Procs {
		if p.Zombie || !p.Released || p.Kind != pLeader && p.Kind != pMember {
			continue
		}
		add(action{Kind: aFork, Pid: p.Pid, Cost: costKernel})
		add(action{Kind: aForkHandler, Pid: p.Pid, Cost: costKernel})
		if p.Kind == pLeader {
			add(action{Kind: aLeaderExit, Pid: p.Pid, Cost: costKernel})
			if !p.Handles {
				add(action{Kind: aHandle, Pid: p.Pid, Cost: costKernel})
			}
			continue
		}
		if !p.Left {
			add(action{Kind: aLeave, Pid: p.Pid, Cost: costKernel})
		}
		add(action{Kind: aMemberDie, Pid: p.Pid, Cost: costKernel})
	}
	// Faults.
	for _, s := range w.Shims {
		switch {
		case s.Stopped:
			add(action{Kind: aSigCont, Pid: s.Pid, Cost: costFault})
		case s.Core.Phase >= core.Gated:
			add(action{Kind: aSigStop, Pid: s.Pid, Cost: costFault})
		}
		if d := w.dir(s.Run); d != nil && d.Listening {
			add(action{Kind: aStray, Arg: s.Run, Cost: costFault})
		}
		if s.Core.Phase == core.Exited {
			add(action{Kind: aReadErr, Arg: s.Run + ":count", Cost: costFault})
		}
		if l := w.leaderOf(s.Run); w.ForkOnKill == "" && s.Core.Scope && l != nil && l.Released && !l.Zombie {
			add(action{Kind: aForkKill, Arg: s.Run, Cost: costFault})
		}
	}
	for _, d := range w.Dirs {
		if d.Where != visible {
			continue
		}
		if !d.SpecBad {
			add(action{Kind: aSpecBad, Arg: d.ID, Cost: costFault})
		}
		for _, what := range []string{"lock", "boot", "census"} {
			if k := d.ID + ":" + what; !slices.Contains(w.ReadErr, k) {
				add(action{Kind: aReadErr, Arg: k, Cost: costFault})
			}
		}
	}
	for _, c := range w.Conns {
		if !c.Reset && (!c.ShimClosed || !c.DaemonClosed) {
			add(action{Kind: aReset, Arg: strconv.FormatUint(c.ID, 10), Cost: costFault})
		}
		if len(c.ToShim) > 0 && !c.Stalled && !c.DaemonClosed {
			add(action{Kind: aStall, Arg: strconv.FormatUint(c.ID, 10), Cost: costFault})
		}
		if len(c.ToDaemon) > 0 && !c.Torn && !c.Reset && !c.ShimClosed {
			add(action{Kind: aTear, Arg: strconv.FormatUint(c.ID, 10), Cost: costFault})
		}
	}
	// Crashes.
	for _, d := range w.Daemons {
		add(action{Kind: aCrashDaemon, Pid: d.Pid, Cost: costCrash})
	}
	for _, s := range w.Shims {
		add(action{Kind: aCrashShim, Pid: s.Pid, Cost: costCrash})
	}
	if len(w.Daemons) > 0 && len(w.Shims) > 0 {
		add(action{Kind: aCrashAll, Cost: costCrash})
	}
	add(action{Kind: aReboot, Cost: costCrash})
	return out
}

func (w *world) hasDaemon() bool {
	return slices.ContainsFunc(w.Daemons, func(d daemonActor) bool { return !d.Printer })
}

func (w *world) hasPrinter() bool {
	return slices.ContainsFunc(w.Daemons, func(d daemonActor) bool { return d.Printer })
}

// askAll is whether a waiting stop-all CLI has yet to reach daemon pid.
func (w *world) askAll(pid int) bool {
	return w.hasPrinter() && !slices.Contains(w.AllPids, pid)
}

// lockHolder is the daemon holding daemon.lock that a CLI request
// reaches: one serving.
func (w *world) lockHolder() *daemonActor {
	if d := w.serving(); d != nil && d.Pid == w.DaemonLock {
		return d
	}
	return nil
}

// pending is the first connection of run not yet accepted.
func (w *world) pending(run string) *conn {
	for i := range w.Conns {
		if c := &w.Conns[i]; c.Run == run && !c.Accepted && !c.ShimClosed {
			return c
		}
	}
	return nil
}

// matchInput is what the ready_log matcher of a run reads: the records
// from child.json's logStart on (section 7).
func matchInput(log []logEntry, start int) []logEntry {
	if start > len(log) {
		return nil
	}
	return log[start:]
}

// readyMatch is whether the ready_log matcher of a held run finds server
// output in its input.
func (w *world) readyMatch(d *daemonActor, r rv.Run) bool {
	if !r.Held() || r.Ready != rv.NotReady || r.Snap.Phase != core.Running {
		return false
	}
	dd := w.dir(r.ID)
	if dd == nil || !dd.Child {
		return false
	}
	for _, l := range w.Logs {
		if l.Server == r.Server {
			return slices.ContainsFunc(matchInput(l.Entries, dd.LogStart), func(e logEntry) bool { return e.Kind == logOutput })
		}
	}
	return false
}

// fairCore lists what daemon d's lifecycle core does on its own: apply
// every exit it is offered, escalate the held runs of a stop-all one
// signal at a time, and end a detach with its final save. They are free:
// the core may do them at any time.
func (w *world) fairCore(d *daemonActor, add func(action)) {
	c := &d.Core
	for _, r := range d.Life.Runs {
		if r.Ended {
			add(action{Kind: aApply, Pid: d.Pid, Arg: r.ID})
		}
		if c.Mode == rv.StopAll && r.Held && r.Asked == 0 && r.Kind < core.SigKill {
			add(action{Kind: aEscalate, Pid: d.Pid, Arg: r.ID, Sig: r.Kind + 1})
		}
	}
	if c.Mode == rv.Detaching {
		add(action{Kind: aFinalSave, Pid: d.Pid})
	}
}

// apply carries out a.
func (w *world) apply(a action, t *topo) {
	w.spend(a.Cost)
	switch a.Kind {
	case aShimEffect:
		w.perfShim(a.Pid, a.Fail)
	case aShimResult:
		s := w.shim(a.Pid)
		ev := s.Result
		s.Result = nil
		w.stepShim(a.Pid, ev)
	case aShimAccept:
		s := w.shim(a.Pid)
		c := w.pending(s.Run)
		c.Accepted = true
		w.stepShim(a.Pid, core.Accepted{Conn: c.ID})
	case aShimRead:
		w.shimRead(a.Pid)
	case aShimObserve:
		s := w.shim(a.Pid)
		w.stepShim(a.Pid, core.LeaderEnded{Exit: core.Exit{Code: w.leaderOf(s.Run).Code}})
	case aShimPump:
		w.toLog(w.shim(a.Pid))
	case aOutput:
		p := w.proc(a.Pid)
		p.Printed = true
		w.shimOf(p.Run).Buf++
	case aShimRecount:
		w.stepShim(a.Pid, core.Recount{})
	case aDaemonEffect:
		w.perfDaemon(a.Pid, a.Lane, a, t)
	case aDaemonResult:
		w.deliver(a.Pid, a.Lane, t)
	case aDaemonFrame:
		w.daemonRead(a.Pid, a.Arg)
	case aDaemonTimer:
		w.stepDaemon(a.Pid, a.Timer)
	case aStopTimeout:
		w.finish(a.Pid, true)
	case aChildExited:
		w.stepDaemon(a.Pid, rv.ChildExited{Lane: rv.Lane{Run: a.Arg}})
	case aReadyMatched:
		d := w.daemon(a.Pid)
		r := d.Core.Run(a.Arg)
		for _, e := range matchInput(w.log(r.Server).Entries, w.dir(a.Arg).LogStart) {
			if e.Kind != logOutput || e.Run != r.ID {
				w.fail("I17: the matcher of %s reads %+v", r.ID, e)
			}
		}
		w.stepDaemon(a.Pid, rv.ReadyMatched{Lane: rv.Lane{Run: a.Arg}})
	case aHangup:
		w.hangup()
	case aDeliver:
		d := w.lockHolder()
		all := w.askAll(d.Pid)
		if all {
			w.AllPids = addInt(w.AllPids, d.Pid)
		} else {
			w.AskDetach = false
		}
		w.Closed = addInt(w.Closed, d.Pid)
		w.stepDaemon(d.Pid, rv.CloseAdmission{All: all})
	case aSpawn:
		w.spawnRun(a.Pid, a.Arg)
	case aCancel:
		w.Cancelled = addStr(w.Cancelled, a.Arg)
		w.stepDaemon(a.Pid, rv.Cancel{Lane: rv.Lane{Run: a.Arg}})
	case aSignal, aEscalate:
		r := w.daemon(a.Pid).Life.run(a.Arg)
		r.Asked, r.Kind = a.Sig, max(r.Kind, a.Sig)
		w.stepDaemon(a.Pid, rv.Signal{Lane: rv.Lane{Run: a.Arg}, Sig: a.Sig})
	case aApply:
		r := w.daemon(a.Pid).Life.run(a.Arg)
		r.Ended = false
		w.Applied = addStr(w.Applied, a.Arg)
		w.stepDaemon(a.Pid, rv.ExitApplied{Lane: rv.Lane{Run: a.Arg}, Crash: true})
	case aFinalSave:
		w.exit(a.Pid, 0)
	case aServiceStart, aSecondStart:
		w.startDaemon(false)
	case aDetach:
		if w.Marker == markerNone {
			w.Marker = markerDetach
		}
		w.AskDetach = w.hasDaemon()
	case aStopAll:
		w.Marker, w.AwaitAnswer = markerAll, true
		w.AllPids = addInt(w.AllPids, w.startDaemon(true))
	case aExplicitStart:
		w.Marker, w.AskDetach = markerNone, false
		w.startDaemon(false)
	case aReload:
		w.Reloaded = true
		w.Config = slices.Clone(t.Reload)
	case aLeaderExit:
		w.exit(a.Pid, 1)
	case aMemberDie:
		w.exit(a.Pid, 1)
	case aFork, aForkHandler:
		p := *w.proc(a.Pid)
		w.spawn(proc{Kind: pMember, Run: p.Run, Pgid: p.Pgid, Sid: p.Sid, Scope: p.Scope, Handles: a.Kind == aForkHandler, Released: true, Left: p.Left})
	case aHandle:
		w.proc(a.Pid).Handles = true
	case aLeave:
		p := w.proc(a.Pid)
		p.Pgid, p.Left = p.Pid, true
	case aSigStop:
		w.shim(a.Pid).Stopped = true
	case aSigCont:
		w.shim(a.Pid).Stopped = false
	case aSpecBad:
		w.dir(a.Arg).SpecBad = true
	case aStray:
		n := w.shimOf(a.Arg).Core.LastSig + 1
		w.Conns = append(w.Conns, conn{ID: w.newConnID(), Run: a.Arg, ToShim: []core.Msg{{Kind: core.MsgSignal, N: n, Sig: core.SigKill}}, DaemonClosed: true})
	case aReset:
		id, _ := strconv.ParseUint(a.Arg, 10, 64)
		c := w.conn(id)
		c.ToShim, c.ToDaemon, c.Reset = nil, nil, true
	case aStall:
		id, _ := strconv.ParseUint(a.Arg, 10, 64)
		w.conn(id).Stalled = true
	case aTear:
		id, _ := strconv.ParseUint(a.Arg, 10, 64)
		c := w.conn(id)
		c.ToDaemon, c.ToShim, c.Torn = c.ToDaemon[:len(c.ToDaemon)-1], nil, true
	case aReadErr:
		w.ReadErr = append(w.ReadErr, a.Arg)
		slices.Sort(w.ReadErr)
	case aForkKill:
		w.ForkOnKill = a.Arg
	case aCrashDaemon, aCrashShim:
		if d := w.daemon(a.Pid); d != nil && d.Printer {
			w.AwaitAnswer = false // the CLI was killed: no answer is due
		}
		w.exit(a.Pid, 137)
	case aCrashAll:
		w.AwaitAnswer = false
		for len(w.Daemons) > 0 {
			w.exit(w.Daemons[0].Pid, 137)
		}
		for len(w.Shims) > 0 {
			w.exit(w.Shims[0].Pid, 137)
		}
	case aReboot:
		w.Procs, w.Shims, w.Daemons, w.Conns, w.DaemonLock = nil, nil, nil, nil, 0
		w.AskDetach, w.AwaitAnswer, w.ForkOnKill = false, false, ""
		for i := range w.Dirs {
			d := &w.Dirs[i]
			d.Lock, d.Listening = nil, false
			if d.Unsynced { // the publication did not reach the disk
				d.Unsynced, d.Where = false, staging
			}
			if d.SettledUnsynced { // nor did F4: the run is settled again
				d.Settled, d.SettledUnsynced = false, false
				w.Undone = addStr(w.Undone, d.ID)
				w.Crashed = slices.DeleteFunc(w.Crashed, func(r string) bool { return r == d.ID })
			}
		}
		w.Boot++
	}
	if !w.hasDaemon() {
		w.AskDetach = false
	}
	w.gc()
	w.prune()
}

// restore is R5 at the inventory: daemon pid's core starts each wanted
// server that no run names.
func (w *world) restore(pid int, t *topo) {
	d := w.daemon(pid)
	if d == nil || !d.Core.Admitting() {
		return
	}
	for _, s := range w.Config {
		if slices.Contains(t.Wanted, s.Name) && !slices.ContainsFunc(w.daemon(pid).Life.Runs, func(r coreRun) bool { return r.Server == s.Name || r.Port == s.Port }) {
			w.spawnRun(pid, s.Name)
		}
	}
}

// spawnRun is a core's Spawn of server.
func (w *world) spawnRun(pid int, name string) {
	d := w.daemon(pid)
	s := w.server(name)
	w.NextRun++
	id := "r" + strconv.Itoa(w.NextRun)
	d.Life.Runs = append(d.Life.Runs, coreRun{ID: id, Server: name, Port: s.Port, Spawning: true})
	w.stepDaemon(pid, rv.Spawn{Lane: rv.Lane{Run: id}, Server: name, Port: s.Port})
	if d := w.daemon(pid); d != nil && d.Core.Run(id) != nil { // accepted: the reservation holds until Released
		for _, o := range d.Life.Runs {
			if o.ID != id && (o.Server == name || o.Port == s.Port) {
				w.fail("I8: daemon %d reserves %s while %s holds %s or port %d", pid, id, o.ID, name, s.Port)
			}
		}
	}
}

func (w *world) shim(pid int) *shimActor {
	for i := range w.Shims {
		if w.Shims[i].Pid == pid {
			return &w.Shims[i]
		}
	}
	return nil
}

func (w *world) startDaemon(printer bool) int {
	p := w.spawn(proc{Kind: pDaemon})
	pid := p.Pid
	w.Daemons = append(w.Daemons, daemonActor{Pid: pid, Printer: printer})
	return pid
}

// boot carries out the next step of daemon d's start, which the shell runs
// before the run view's inventory: take daemon.lock (a daemon that cannot
// exits, the CLI waits for it), sweep the staging and settled directories,
// read the stop marker (any marker ends a daemon's start; the CLI of
// `daemon stop --all` goes on to stop everything), then hand the inventory
// to the run view.
func (w *world) boot(d *daemonActor, t *topo) {
	pid := d.Pid
	switch d.Boot {
	case bootLock:
		if w.DaemonLock != 0 {
			w.exit(pid, 0)
			return
		}
		w.DaemonLock = pid
	case bootSweep:
		for _, dd := range w.Dirs {
			if (dd.Where != visible || dd.Settled) && w.alive(dd.ID) {
				w.fail("I21: a process of %s lives under a staging or settled directory", dd.ID)
			}
		}
		w.Dirs = slices.DeleteFunc(w.Dirs, func(dd dir) bool { return dd.Where != visible || dd.Settled })
	case bootMarker:
		if !d.Printer && w.Marker != markerNone {
			w.exit(pid, 0)
			return
		}
		if d.Printer {
			w.AllPids = addInt(w.AllPids, pid)
		}
	case bootInventory:
		d.Boot = bootUp
		var found []rv.Found
		for _, dd := range w.Dirs {
			if dd.Where == visible {
				found = append(found, rv.Found{ID: dd.ID, Server: dd.Server, Port: dd.Port, SpecOK: !dd.SpecBad})
			}
		}
		w.stepDaemon(pid, rv.Inventoried{Found: found})
		if slices.Contains(w.AllPids, pid) {
			w.stepDaemon(pid, rv.CloseAdmission{All: true})
		}
		w.restore(pid, t)
		return
	case bootUp:
		return
	}
	d.Boot++
}

// finish ends a stop-all as its process does: the CLI prints its verdict
// once no run is left, or at the deadline, success when every run left has
// ended; the asked daemon exits once every run left is recorded with a
// reason.
func (w *world) finish(pid int, timeout bool) {
	d := w.daemon(pid)
	if d == nil || d.Boot != bootUp || d.Core.Mode != rv.StopAll {
		return
	}
	ended := true
	for _, r := range d.Core.Runs {
		_, idle := r.Session.(rv.Idle)
		if !timeout && (d.Printer || r.Kind != rv.Watched || !idle) {
			return
		}
		ended = ended && (r.Kind == rv.Ended || r.Kind == rv.Settled)
	}
	if d.Printer {
		w.AwaitAnswer = false
		if ended {
			for _, dd := range w.Dirs {
				if w.alive(dd.ID) {
					w.fail("I19: stop-all prints success while a process of %s lives", dd.ID)
				}
			}
			if w.DaemonLock != pid {
				w.fail("I19: stop-all prints success without daemon.lock")
			}
		}
	}
	w.exit(pid, 0)
}

func (w *world) server(name string) server {
	for _, s := range w.Config {
		if s.Name == name {
			return s
		}
	}
	return server{}
}

// readErr consumes a one-shot read error.
func (w *world) readErr(run, what string) bool {
	k := run + ":" + what
	if !slices.Contains(w.ReadErr, k) {
		return false
	}
	w.ReadErr = slices.DeleteFunc(w.ReadErr, func(x string) bool { return x == k })
	return true
}

func (w *world) stepShim(pid int, ev core.Event) {
	s := w.shim(pid)
	if s == nil {
		return
	}
	var out []core.Effect
	s.Core, out = core.Step(s.Core, ev)
	if f, ok := ev.(core.Frame); ok {
		for _, e := range out {
			if k, ok := e.(core.Kill); ok {
				w.checkFrame(s.Run, f, k)
			}
		}
	}
	s.Queue = append(s.Queue, out...)
}

// checkFrame holds a kill the shim decided on against the signal ledger's
// frames: the frame came on a connection whose hello the shim read (I11),
// from a daemon, and asks for that number and signal (I9).
func (w *world) checkFrame(run string, f core.Frame, k core.Kill) {
	c := w.conn(f.Conn)
	switch {
	case c == nil || !c.HelloRead:
		w.fail("I11: shim of %s handled a frame before hello", run)
	case c.Daemon == 0:
		w.fail("I9: shim of %s kills for a client that is no daemon", run)
	case k.N != f.Msg.N || k.Sig != f.Msg.Sig || k.Conn != f.Conn:
		w.fail("I9: shim of %s kills %d with %d for frame %+v", run, k.N, k.Sig, f.Msg)
	}
}

// stepDaemon steps a daemon with the checks of a step (I18, I22). Its Now
// effects are carried out at once, its reports handed to its core and
// checked against the contract; the other effects wait in its lanes. A
// stop-all that is done ends its process.
func (w *world) stepDaemon(pid int, ev rv.Event) {
	d := w.daemon(pid)
	if d == nil {
		return
	}
	before := d.Core.Clone()
	out := d.Core.Step(ev)
	w.checkLane(before, d.Core, ev, out)
	w.checkStale(before, d.Core, ev)
	w.checkStart(before, d.Core, ev)
	for _, e := range out {
		switch e := e.(type) {
		case rv.Signalled:
			w.checkSignalled(before, ev, e)
			w.report(d, e)
		case rv.Report:
			w.report(d, e)
		case rv.Now:
			w.connEffect(d, e)
		default:
			d.Queue = append(d.Queue, e)
		}
	}
	w.finish(pid, false)
}

// checkStart is d4's budget: a spawn job ends without a proven session
// only at its start timeout, when the shim exits, or on a reply that
// rejects the hello; an unanswered hello or a failed dial only redials.
func (w *world) checkStart(before, after rv.Daemon, ev rv.Event) {
	id := rv.RunOf(ev)
	if b := before.Run(id); b == nil || b.Kind != rv.Launched {
		return
	}
	if a := after.Run(id); a != nil && (a.Kind == rv.Launched || a.Held()) {
		return
	}
	switch ev.(type) {
	case rv.StartTimeout, rv.ChildExited, rv.StatusFrame, rv.ErrorFrame:
	default:
		w.fail("d4: %T ends the start of %s before its timeout", ev, id)
	}
}

// checkSignalled holds a Signalled against the kill ledger: an executed
// result only for a request number whose kill executed (with that result
// when an ack reports it), a refused or failed one only for one whose
// kill did not.
func (w *world) checkSignalled(before rv.Daemon, ev rv.Event, e rv.Signalled) {
	r := before.Run(e.Run)
	if r == nil {
		w.fail("Signalled: %s is answered with no signal out", e.Run)
		return
	}
	k := w.killOf(e.Run, r.Sig.N)
	_, ack := ev.(rv.AckFrame)
	switch executed := e.Result == core.Delivered || e.Result == core.Empty; {
	case executed && k == nil, !executed && k != nil:
		w.fail("Signalled: signal %d of %s reported %v, its kill %+v", r.Sig.N, e.Run, e.Result, k)
	case executed && ack && k.Res != e.Result:
		w.fail("Signalled: signal %d of %s acked %v, its kill %v", r.Sig.N, e.Run, e.Result, k.Res)
	}
}

// connEffect carries out a write to or the close of a run's connection.
// A signal frame is checked against the signal ledger when it is written:
// this daemon's core asks for it, and the daemon holds the connection as
// the run's proven session, from a valid first status it read on it (I9).
func (w *world) connEffect(d *daemonActor, e rv.Effect) {
	switch e := e.(type) {
	case rv.CloseConn:
		if c := w.conn(e.Conn); c != nil {
			c.DaemonClosed = true
		}
	case rv.SendSignal:
		c := w.conn(e.Conn)
		switch r := d.Core.Run(e.Run); {
		case d.Life.run(e.Run) == nil || d.Life.run(e.Run).Asked != e.Sig:
			w.fail("I9: daemon %d sends signal %d to %s its core did not ask for", d.Pid, e.Sig, e.Run)
		case r == nil || !r.Held() || r.Conn() != e.Conn || !w.proved(d, e.Run, e.Conn):
			w.fail("I9: daemon %d writes a signal to %s on a session it does not hold as proven", d.Pid, e.Run)
		}
		if c != nil && !c.DaemonClosed && !c.Reset && !c.Torn {
			c.ToShim = append(c.ToShim, core.Msg{Kind: core.MsgSignal, N: e.N, Sig: e.Sig})
		}
	}
}

// proved is whether daemon d read a valid first status of run on
// connection id, and nothing invalid since.
func (w *world) proved(d *daemonActor, run string, id uint64) bool {
	c := w.conn(id)
	return c != nil && c.Proved && c.Run == run && c.Daemon == d.Pid
}

// report hands a report to daemon d's core and checks it: a session is
// held only on a connection whose first status from this run the daemon
// read, and with the last status read on it (C5); an end agrees with the
// facts (C1 to C4); a spawn is answered exactly once and before its run
// is released; and a run is released only once settled exists (F4) or its
// directory never became visible.
func (w *world) report(d *daemonActor, e rv.Report) {
	run := rv.RunOf(e)
	r := d.Life.run(run)
	if _, ok := e.(rv.Recorded); r == nil && !ok {
		w.fail("Ledger: %T of %s, which holds no reservation", e, run)
		return
	}
	if r == nil { // the inventory introduces the run
		d.Life.Runs = append(d.Life.Runs, coreRun{ID: run})
		slices.SortFunc(d.Life.Runs, func(a, b coreRun) int { return strings.Compare(a.ID, b.ID) })
		r = d.Life.run(run)
	}
	switch e := e.(type) {
	case rv.Held:
		id := d.Core.Run(run).Conn()
		if !w.proved(d, run, id) {
			w.fail("C5: daemon %d holds %s without an answered hello", d.Pid, run)
		} else if e.Status != w.conn(id).Last {
			w.fail("Held: daemon %d holds %s with a status its shim did not send last", d.Pid, run)
		}
		r.Spawning, r.Held, r.Kind = false, true, max(r.Kind, e.Status.LastKind)
	case rv.Recorded:
		r.Server, r.Port, r.Held = e.Server, e.Port, false
	case rv.SpawnFailed, rv.SpawnUnresolved:
		if !r.Spawning {
			w.fail("d4: the spawn of %s is answered again, or was never asked", run)
		}
		r.Spawning = false
	case rv.Signalled:
		r.Asked = 0
	case rv.RunEnded:
		r.Held, r.Asked, r.Ended = false, 0, true
		w.checkEnd(run, e.Exit)
	case rv.Released:
		if r.Spawning {
			w.fail("d4: %s released before its spawn was answered", run)
		}
		if dd := w.dir(run); dd != nil && dd.Where == visible && !dd.Settled {
			w.fail("F4: %s released while its directory is visible without settled", run)
		}
		d.Life.Runs = slices.DeleteFunc(d.Life.Runs, func(x coreRun) bool { return x.ID == run })
	}
}

// checkEnd holds an end against what happened to the run: never ran only
// without child.json (C1), the exit end.json records (C2), a reboot only
// across boots (C3).
func (w *world) checkEnd(run string, x rv.Evidence) {
	dd := w.dir(run)
	if dd == nil {
		return
	}
	switch {
	case x.End == rv.NeverRan && dd.Child:
		w.fail("C1: %s counts as never ran with child.json", run)
	case x.End == rv.Rebooted && dd.Boot == w.Boot:
		w.fail("C3: %s counts as rebooted in the boot it started in", run)
	case x.End == rv.ExitedRun && (!dd.End || !x.Known || x.Code != dd.EndCode || x.Stopped != dd.EndStopped):
		w.fail("C2: %s ends with %+v, end.json says code %d, stopped %v", run, x, dd.EndCode, dd.EndStopped)
	case x.End == rv.Lost && x.Stopped && !dd.Killed:
		w.fail("C4: %s counts as stopped with no signal executed", run)
	}
}

// perfShim carries out the shim's next effect (section 3.4).
func (w *world) perfShim(pid int, fail bool) {
	s := w.shim(pid)
	e := s.Queue[0]
	s.Queue = s.Queue[1:]
	run := s.Run
	d := w.dir(run)
	var ev core.Event
	switch e := e.(type) {
	case core.CheckLock:
		ev = core.LockChecked{OK: slices.Contains(d.Lock, pid)}
	case core.ReadSpec:
		ev = core.SpecRead{Err: core.SpecOK, Scope: d.Scope}
		if d.SpecBad {
			ev = core.SpecRead{Err: core.SpecOther}
		}
	case core.Listen:
		d.Listening = true
		ev = core.Listening{OK: true}
	case core.StartGate:
		l := w.spawn(proc{Kind: pLeader, Run: run, Scope: d.Scope})
		ev = core.GateStarted{OK: true, PGID: l.Pid}
	case core.WriteBanner:
		lg := w.log(d.Server)
		lg.Entries = append(lg.Entries, logEntry{Run: run, Kind: logBanner})
		ev = core.BannerWritten{OK: true, Pos: core.LogPos{Off: len(lg.Entries)}}
	case core.WriteChild:
		if d.Where != visible || d.Child {
			w.fail("I2: child.json of %s written in %v or twice", run, d.Where)
		}
		if !fail {
			d.Child, d.ChildPGID, d.ChildStart, d.LogStart = true, e.PGID, w.leaderOf(run).Start, e.LogStart.Off
		}
		s.Result = core.ChildWritten{OK: !fail}
	case core.ReleaseGate:
		if !d.Child {
			w.fail("I3: gate of %s opened without child.json", run)
		}
		w.leaderOf(run).Released = true
		ev = core.GateReleased{}
	case core.SendStatus:
		w.toDaemon(e.Conn, frame{Status: e.Status})
	case core.SendAck:
		w.toDaemon(e.Conn, frame{Ack: true, N: e.N, Result: e.Result})
	case core.SendError:
		w.toDaemon(e.Conn, frame{Error: true})
	case core.CloseConn:
		if c := w.conn(e.Conn); c != nil {
			c.ShimClosed = true
		}
	case core.Kill:
		// The signal ledger's syscall: the group's leader released and not
		// reaped, each number executed at most once.
		if l := w.leaderOf(run); l == nil || !l.Released || s.Core.Phase != core.Running && s.Core.Phase != core.Exited {
			w.fail("I9: shim of %s kills in %v without its released leader", run, s.Core.Phase)
		}
		errno := w.kill(run, e.PGID, e.Sig, d.Scope)
		if errno == core.OK || errno == core.ESRCH {
			if w.killOf(run, e.N) != nil {
				w.fail("I10: signal %d of %s executed twice", e.N, run)
			}
			res := core.Delivered
			if errno == core.ESRCH {
				res = core.Empty
			}
			w.Kills = append(w.Kills, killRec{Run: run, N: e.N, Res: res})
			d.Killed = true
		}
		ev = core.Killed{Conn: e.Conn, N: e.N, Sig: e.Sig, Errno: errno}
	case core.KillScope:
		w.kill(run, 0, core.SigKill, true)
	case core.Count:
		n := w.members(run, s.Core.PGID, d.Scope)
		if w.readErr(run, "count") {
			n = -1
		}
		ev = core.Counted{Members: n}
	case core.Drain:
		w.toLog(s)
		ev = core.Drained{}
	case core.WriteEnd:
		if !d.Child || d.End {
			w.fail("I2: end.json of %s without child.json or twice", run)
		}
		if s.Buf > 0 {
			w.fail("I16: end.json of %s written while the PTY holds output", run)
		}
		if !fail {
			d.End, d.EndCode, d.EndStopped = true, e.Exit.Code, e.Stopped
		}
		s.Result = core.EndWritten{OK: !fail}
	case core.Retire:
		d.Listening = false
		w.exit(pid, 0)
	case core.Quit:
		w.exit(pid, e.Code)
	}
	if ev != nil {
		w.stepShim(pid, ev)
	}
	if s := w.shim(pid); s != nil && s.Result == nil && len(s.Queue) > 0 && invisibleShim(s.Queue[0]) {
		w.perfShim(pid, false)
	}
}

// killOf is the ledger's executed kill of request n of run, if any.
func (w *world) killOf(run string, n uint64) *killRec {
	for i := range w.Kills {
		if w.Kills[i].Run == run && w.Kills[i].N == n {
			return &w.Kills[i]
		}
	}
	return nil
}

// toLog moves the PTY output the shim holds to its server's log: never
// after end.json (I16).
func (w *world) toLog(s *shimActor) {
	d := w.dir(s.Run)
	if s.Buf > 0 && d.End {
		w.fail("I16: shim of %s writes output after end.json", s.Run)
	}
	lg := w.log(d.Server)
	for range s.Buf {
		lg.Entries = append(lg.Entries, logEntry{Run: s.Run, Kind: logOutput})
	}
	s.Buf = 0
}

// invisibleShim is a step that reads only what no other actor changes and
// writes nothing another actor reads: a crash before it and a crash after
// the step before it leave the same world, so it runs with that step.
func invisibleShim(e core.Effect) bool {
	switch e.(type) {
	case core.CheckLock, core.ReadSpec:
		return true
	}
	return false
}

// kill is kill(-pgid, sig) by the shim of run, or with pgid 0 a sweep of
// its scope; in scope mode SIGKILL ends every process of the scope
// (section 8.2). A process that handles SIGINT and SIGTERM survives them.
func (w *world) kill(run string, pgid int, sig core.Sig, scope bool) core.Errno {
	var targets []int
	for _, p := range w.Procs {
		if !p.Zombie && (p.Kind == pLeader || p.Kind == pMember) && (pgid != 0 && p.Pgid == pgid || scope && sig == core.SigKill && p.Scope && p.Run == run) {
			targets = append(targets, p.Pid)
		}
	}
	errno := core.OK
	if !slices.ContainsFunc(targets, func(pid int) bool { return w.proc(pid).Pgid == pgid }) && pgid != 0 {
		errno = core.ESRCH
	}
	if scope && sig == core.SigKill && w.ForkOnKill == run && len(targets) > 0 {
		w.ForkOnKill = "" // a member forks after the sweep read the scope
		p := w.proc(targets[len(targets)-1])
		w.spawn(proc{Kind: pMember, Run: run, Pgid: p.Pgid, Sid: p.Sid, Scope: true, Released: true, Left: p.Left})
	}
	for _, pid := range targets {
		if sig == core.SigKill || !w.proc(pid).Handles {
			w.exit(pid, 128+int(sig))
		}
	}
	return errno
}

func (w *world) toDaemon(id uint64, f frame) {
	c := w.conn(id)
	if c == nil || c.ShimClosed || c.DaemonClosed || c.Reset || c.Torn {
		return
	}
	if n := len(c.ToDaemon); !f.Ack && !f.Error && n > 1 && !c.ToDaemon[n-1].Ack {
		c.ToDaemon[n-1] = f // an unsent push is replaced by a newer one
		return
	}
	c.ToDaemon = append(c.ToDaemon, f)
}

func (w *world) shimRead(pid int) {
	s := w.shim(pid)
	c := w.conn(s.Core.Conn)
	if len(c.ToShim) == 0 || c.Stalled || c.Reset || c.Torn {
		c.ShimClosed = true
		w.stepShim(pid, core.Closed{Conn: c.ID})
		return
	}
	m := c.ToShim[0]
	c.ToShim = c.ToShim[1:]
	if m.Kind == core.MsgHello && !c.HelloRead {
		c.HelloRead = true
		for _, o := range w.Conns {
			if o.ID == c.ID {
				break
			}
			if o.Run == s.Run && !o.Stalled && (!o.ShimClosed || len(o.ToShim) > 0) {
				w.fail("I11: hello of conn %d of %s answered before conn %d was handled", c.ID, s.Run, o.ID)
			}
		}
	}
	w.stepShim(pid, core.Frame{Conn: c.ID, Msg: m})
}

// daemonRead is the reader of a run's connection: it delivers the next
// frame with the connection it was read from, and keeps the ledger's
// record of what the daemon read.
func (w *world) daemonRead(pid int, run string) {
	d := w.daemon(pid)
	c := w.conn(d.Core.Run(run).Conn())
	on := rv.On{Lane: rv.Lane{Run: run}, Conn: c.ID}
	if len(c.ToDaemon) == 0 {
		c.DaemonClosed = true
		w.stepDaemon(pid, rv.EOF{On: on})
		return
	}
	f := c.ToDaemon[0]
	c.ToDaemon = c.ToDaemon[1:]
	switch {
	case f.Ack:
		w.stepDaemon(pid, rv.AckFrame{On: on, N: f.N, Result: f.Result})
	case f.Error: // the fake shim's only error reply is to a hello of another level
		c.Proved, c.Read = false, true
		w.stepDaemon(pid, rv.ErrorFrame{On: on, Version: true})
	default:
		valid := f.Status.ID == run && f.Status.Proto == core.Proto
		c.Proved, c.Read, c.Last = valid && (c.Proved || !c.Read), true, f.Status
		w.stepDaemon(pid, rv.StatusFrame{On: on, Status: f.Status})
	}
}

// perfDaemon carries out the head effect of one lane of a daemon. The
// result of a write or a fork reaches the daemon as a step of its own.
func (w *world) perfDaemon(pid int, lane string, a action, t *topo) {
	d := w.daemon(pid)
	if d.Boot < bootUp {
		w.boot(d, t)
		return
	}
	i := slices.IndexFunc(d.Queue, func(e rv.Effect) bool { return rv.RunOf(e) == lane })
	e := d.Queue[i]
	d.Queue = slices.Delete(d.Queue, i, i+1)
	ev := w.effect(d, e, a, t)
	if ev == nil {
		w.fuse(pid, lane, t)
		return
	}
	if split(e) {
		d.Pending = append(d.Pending, pending{Lane: lane, Ev: ev})
		return
	}
	w.stepDaemon(pid, ev)
	w.fuse(pid, lane, t)
}

// deliver hands a daemon the result of an effect it carried out; the
// result of a fork closes the daemon's copy of the lock.
func (w *world) deliver(pid int, lane string, t *topo) {
	d := w.daemon(pid)
	i := slices.IndexFunc(d.Pending, func(p pending) bool { return p.Lane == lane })
	ev := d.Pending[i].Ev
	d.Pending = slices.Delete(d.Pending, i, i+1)
	if _, ok := ev.(rv.ShimForked); ok {
		if dd := w.dir(lane); dd != nil {
			dd.Lock = slices.DeleteFunc(dd.Lock, func(h int) bool { return h == pid })
		}
	}
	w.stepDaemon(pid, ev)
	w.fuse(pid, lane, t)
}

// fuse runs the lane's next effect at once when no other actor can tell
// the difference.
func (w *world) fuse(pid int, lane string, t *topo) {
	d := w.daemon(pid)
	if d == nil || slices.ContainsFunc(d.Pending, func(p pending) bool { return p.Lane == lane }) {
		return
	}
	if i := slices.IndexFunc(d.Queue, func(e rv.Effect) bool { return rv.RunOf(e) == lane }); i >= 0 && invisibleDaemon(d.Queue[i]) {
		w.perfDaemon(pid, lane, action{}, t)
	}
}

// invisibleDaemon is invisibleShim for the daemon: T1's read of a log no
// one writes any more.
func invisibleDaemon(e rv.Effect) bool {
	_, ok := e.(rv.ReadLog)
	return ok
}

// effect carries out one daemon effect and returns its result, if any.
func (w *world) effect(d *daemonActor, e rv.Effect, a action, t *topo) rv.Event {
	pid := d.Pid
	switch e := e.(type) {
	case rv.StageDir:
		if a.Fail { // the worker removes what it made
			return rv.Staged{Lane: e.Lane}
		}
		w.Dirs = append(w.Dirs, dir{ID: e.Run, Where: staging, Server: e.Server, Port: e.Port, Boot: w.Boot, Scope: t.Scope, Lock: []int{pid}})
		slices.SortFunc(w.Dirs, func(a, b dir) int { return strings.Compare(a.ID, b.ID) })
		return rv.Staged{Lane: e.Lane, OK: true}
	case rv.Publish:
		return w.publish(d, e.Run, a)
	case rv.Launch:
		dd := w.dir(e.Run)
		if dd.Where != visible {
			w.fail("I21: shim of %s started from a staging directory", e.Run)
		}
		if a.Fail { // the fork failed; the result closes the worker's lock
			return rv.ShimForked{Lane: e.Lane}
		}
		p := w.spawn(proc{Kind: pShim, Run: e.Run, Scope: dd.Scope})
		if slices.Contains(dd.Lock, pid) { // the shim inherits the description
			dd.Lock = append(dd.Lock, p.Pid)
		} else {
			w.fail("I5: %s forked without the spawn worker holding its lock", e.Run)
		}
		w.Shims = append(w.Shims, shimActor{Pid: p.Pid, Run: e.Run})
		w.stepShim(p.Pid, core.Boot{ID: e.Run})
		return rv.ShimForked{Lane: e.Lane, OK: true}
	case rv.ProbeRun:
		return rv.Probed{Try: e.Try, Inputs: w.inputs(e.Run)}
	case rv.Dial:
		var id uint64
		if dd := w.dir(e.Run); dd != nil && dd.Listening {
			id = w.newConnID()
			w.Conns = append(w.Conns, conn{ID: id, Run: e.Run, Daemon: pid, ToShim: []core.Msg{{Kind: core.MsgHello, Proto: core.Proto}}})
		}
		return rv.Dialed{Try: e.Try, Conn: id}
	case rv.CloseConn, rv.SendSignal:
		// Only a run view that queues a Now effect gets here: it is carried
		// out late, as such a shell would, so the checks see it.
		w.connEffect(d, e)
	case rv.CreateReady:
		dd := w.dir(e.Run)
		if !dd.Child || dd.Ready {
			w.fail("I2: ready of %s without child.json or twice", e.Run)
		}
		if !a.Fail {
			dd.Ready = true
		}
		return rv.ReadyCreated{Lane: e.Lane, OK: !a.Fail}
	case rv.FireRecover:
		if slices.Contains(w.Recovered, e.Run) {
			w.fail("I15: on_recover of %s fired twice", e.Run)
		}
		w.Recovered = append(w.Recovered, e.Run)
	case rv.ReadLog:
		return rv.LogRead(e)
	case rv.CreateSettled:
		// Three receipts: created, created with a failed sync (a failure,
		// F4 exists), and found, due only to the daemon that created it.
		dd := w.dir(e.Run)
		if dd.Settled { // T3 is skipped when F4 exists
			if dd.SettledBy != pid {
				w.fail("F4: daemon %d finds settled of %s, which it did not create", pid, e.Run)
			}
			return rv.SettledCreated{Lane: e.Lane, OK: true}
		}
		if len(dd.Lock) > 0 {
			w.fail("I2: settled of %s with the lock held", e.Run)
		}
		if !slices.Contains(w.Applied, e.Run) {
			w.fail("I14: settled of %s before a core applied its exit", e.Run)
		}
		if !a.Fail {
			dd.Settled, dd.SettledUnsynced, dd.SettledBy = true, a.Sync, pid
		}
		return rv.SettledCreated{Lane: e.Lane, OK: !a.Fail && !a.Sync}
	case rv.FireEffects:
		if e.Crash {
			if slices.Contains(w.Crashed, e.Run) {
				w.fail("I15: on_crash of %s fired twice", e.Run)
			}
			w.Crashed = append(w.Crashed, e.Run)
		}
		for _, dd := range w.Dirs {
			if dd.Server == e.Server && len(dd.Lock) > 0 {
				w.fail("I16: daemon writes the log of %s while %s holds its lock", e.Server, dd.ID)
			}
		}
		lg := w.log(e.Server)
		lg.Entries = append(lg.Entries, logEntry{Kind: logDaemon})
		return rv.Fired{Lane: e.Lane}
	case rv.Remove:
		if dd := w.dir(e.Run); dd != nil && !dd.Settled {
			w.fail("I2: %s removed without settled", e.Run)
		}
		if !a.Fail {
			w.Dirs = slices.DeleteFunc(w.Dirs, func(dd dir) bool { return dd.ID == e.Run })
		}
	}
	return nil
}

// publish is step d2, under the admission lock.
func (w *world) publish(d *daemonActor, run string, a action) rv.Event {
	dd := w.dir(run)
	l := rv.Lane{Run: run}
	if !d.Core.MayPublish(run) {
		w.Dirs = slices.DeleteFunc(w.Dirs, func(x dir) bool { return x.ID == run })
		return rv.PublishDone{Lane: l, Outcome: rv.PublishCancelled}
	}
	if a.Fail {
		w.Dirs = slices.DeleteFunc(w.Dirs, func(x dir) bool { return x.ID == run })
		return rv.PublishDone{Lane: l, Outcome: rv.PublishFailed}
	}
	if slices.Contains(w.Cancelled, run) {
		w.fail("Cancel: %s published after its core cancelled it", run)
	}
	if slices.Contains(w.Closed, d.Pid) || d.Printer {
		w.fail("I20: %s published by daemon %d after admission closed", run, d.Pid)
	}
	for _, o := range w.Dirs {
		if o.Where == visible && !o.Settled && (o.Server == dd.Server || o.Port == dd.Port) {
			w.fail("I8: %s published while %s still names %s or port %d", run, o.ID, dd.Server, dd.Port)
		}
	}
	dd.Where, dd.Unsynced = visible, a.Sync
	return rv.PublishDone{Lane: l, Outcome: rv.PublishedOK}
}

// inputs is what classify reads for run: the lock first, then the files,
// then the membership of a dead shim's group.
func (w *world) inputs(run string) rv.Inputs {
	dd := w.dir(run)
	if dd == nil {
		return rv.Inputs{}
	}
	in := rv.Inputs{Lock: rv.LockFree, FilesOK: !dd.SpecBad, Child: dd.Child, Ready: dd.Ready, End: dd.End, EndCode: dd.EndCode,
		EndStopped: dd.EndStopped, Settled: dd.Settled, BootSpec: strconv.Itoa(dd.Boot), BootNow: strconv.Itoa(w.Boot)}
	switch {
	case w.readErr(run, "lock"):
		in.Lock = rv.LockUnknown
	case len(dd.Lock) > 0:
		in.Lock = rv.LockHeld
	case dd.Child && !dd.End:
		in.Members = rv.Members(strconv.Itoa(dd.ChildStart), w.groupObs(dd))
	}
	if w.readErr(run, "boot") {
		in.BootNow = ""
	}
	return in
}

func addInt(s []int, v int) []int {
	if slices.Contains(s, v) {
		return s
	}
	s = append(s, v)
	slices.Sort(s)
	return s
}

func addStr(s []string, v string) []string {
	if slices.Contains(s, v) {
		return s
	}
	s = append(s, v)
	slices.Sort(s)
	return s
}
