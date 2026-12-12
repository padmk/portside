package explore

import (
	"fmt"
	"slices"

	"github.com/padmk/portside/internal/shim/core"
	rv "github.com/padmk/portside/internal/supervisor/runview"
)

// checkState is the part of section 11.3's safety that is a property of
// one state; the rest is checked where the step happens (actions_test.go).
func (w *world) checkState() {
	for i, a := range w.Dirs {
		if (a.Ready || a.End) && !a.Child {
			w.fail("I2: %s has ready or end.json without child.json", a.ID)
		}
		// A run whose F4 a reboot undid may share its name until it is
		// settled again: nothing of it runs after the reboot (2.2).
		if a.Where != visible || a.Settled || slices.Contains(w.Undone, a.ID) {
			continue
		}
		for _, b := range w.Dirs[i+1:] {
			if b.Where == visible && !b.Settled && !slices.Contains(w.Undone, b.ID) && (a.Server == b.Server || a.Port == b.Port) {
				w.fail("I1: %s and %s both name %s or port %d", a.ID, b.ID, a.Server, a.Port)
			}
		}
	}
	for _, d := range w.Dirs {
		for _, h := range d.Lock {
			if !w.mayHold(h, d) {
				w.fail("I5: pid %d holds the lock of %s", h, d.ID)
			}
		}
		if s := w.shimOf(d.ID); s != nil && !slices.Contains(d.Lock, s.Pid) {
			w.fail("I5: the shim of %s lives without its lock", d.ID)
		}
	}
	for _, p := range w.Procs {
		if p.Kind == pDaemon || p.Zombie || p.Left && !p.Scope {
			continue
		}
		if d := w.dir(p.Run); d == nil || d.Where != visible && !d.Unsynced {
			w.fail("I7/I21: pid %d of %s lives without a visible run directory", p.Pid, p.Run)
		}
	}
	for _, d := range w.Daemons {
		for _, r := range d.Core.Runs {
			if (r.Kind == rv.Ended || r.Kind == rv.Settled) && w.alive(r.ID) {
				w.fail("I6: daemon %d holds %s as ended while a process of it lives", d.Pid, r.ID)
			}
		}
	}
}

// mayHold is I5: only the spawn worker before the fork closes its copy,
// and the shim, hold a run's lock.
func (w *world) mayHold(pid int, d dir) bool {
	if s := w.shimOf(d.ID); s != nil && s.Pid == pid {
		return true
	}
	dm := w.daemon(pid)
	if dm == nil {
		return false
	}
	r := dm.Core.Run(d.ID)
	return r != nil && (r.Kind == rv.Reserved || r.Kind == rv.Cancelled || r.Kind == rv.Published)
}

// progress is P1 to P4, and the run view's side of the contract, checked
// at the end of a fair run (no adversary, every process scheduled but a
// stopped shim, the core doing its own part).
func (w *world) progress() string {
	if w.AwaitAnswer {
		return "P3: the stop-all CLI never prints its verdict"
	}
	d := w.serving()
	if d == nil && w.Marker == markerDetach {
		return "" // detached on purpose: nothing runs to make progress
	}
	for _, dd := range w.Dirs {
		switch {
		case dd.Where != visible:
			return "P4: " + dd.ID + " is a staging directory after a daemon start"
		case dd.Settled: // released; its removal is best effort
		case !dd.SpecBad && !w.alive(dd.ID):
			return "P2: " + dd.ID + " has no shim and no members but is not settled"
		}
		if s := w.shimOf(dd.ID); d == nil && w.Marker == markerAll && s != nil && !s.Stopped && !dd.SpecBad {
			return "P3: " + dd.ID + " still has its shim after stop-all"
		}
	}
	if d == nil {
		return ""
	}
	for _, dd := range w.Dirs {
		if dd.Settled {
			continue
		}
		r := d.Core.Run(dd.ID)
		if r == nil {
			return "P1: " + dd.ID + " is neither held nor recorded with a reason"
		}
		if !r.Held() && !(r.Kind == rv.Watched && r.Why != rv.WhyPending) {
			return "P1: " + dd.ID + " is neither held nor recorded with a reason"
		}
		if r.Held() && r.Snap.Phase == core.Running && dd.Ready == false && w.printed(dd) {
			return "P1: ready_log of " + dd.ID + " never matches its output"
		}
	}
	for _, r := range d.Core.Runs {
		if r.Kind == rv.Ended || r.Kind == rv.Settled { // F4 alone may not be durable
			return "P2: " + r.ID + " is never released"
		}
	}
	for _, c := range d.Life.Runs {
		if c.Spawning {
			return "d4: the spawn of " + c.ID + " is never answered"
		}
		if r := d.Core.Run(c.ID); c.Asked != 0 && r != nil && r.Held() {
			return "Signalled: the signal to " + c.ID + " is never answered"
		}
	}
	return ""
}

// printed is whether the log holds output of d's own run.
func (w *world) printed(d dir) bool {
	return slices.ContainsFunc(w.Logs, func(l serverLog) bool {
		return l.Server == d.Server && slices.ContainsFunc(l.Entries, func(e logEntry) bool { return e.Kind == logOutput && e.Run == d.ID })
	})
}

// fairNext is the next action of a fair run: the first free action that
// is not a timer, else the first timer by priority. A service manager's
// restart counts as a timer, and it does not restart a daemon that was
// detached on purpose.
func (w *world) fairNext(t *topo) (action, bool) {
	var timers []action
	for _, a := range w.enumerate(t) {
		switch {
		case a.Fail || a.Sync:
		case a.Kind == aServiceStart && w.Marker == markerDetach:
		case isTimer(a):
			timers = append(timers, a)
		case a.Cost != free:
		default:
			return a, true
		}
	}
	if len(timers) == 0 {
		return action{}, false
	}
	slices.SortStableFunc(timers, func(a, b action) int { return timerRank(a) - timerRank(b) })
	return timers[0], true
}

// isTimer is an action that waits for time: the daemon's timers, the
// shim's recount, and a service manager's restart.
func isTimer(a action) bool {
	switch a.Kind {
	case aDaemonTimer, aStopTimeout, aShimRecount, aServiceStart:
		return true
	default:
		return false
	}
}

// timerRank orders the timers of a fair run: the short ones first, the
// deadlines last, a service manager's throttled restart after them.
func timerRank(a action) int {
	switch a.Kind {
	case aShimRecount:
		return 2
	case aServiceStart:
		return 8
	default:
	}
	switch a.Timer.(type) {
	case rv.Retry:
		return 0
	case rv.Redial:
		return 1
	case rv.Backoff:
		return 3
	case rv.Deadline:
		return 4
	case rv.StartTimeout:
		return 5
	}
	return 6
}

// quiet is a state with nothing left to do but timers.
func (w *world) quiet(t *topo) bool {
	for _, a := range w.enumerate(t) {
		if a.Cost == free && !isTimer(a) {
			return false
		}
	}
	return true
}

// checkLane is I18: a run's lane is a function of its own run, so the
// order of lanes cannot matter. For every event of a run's lane but
// Spawn, a daemon holding only that run (with the same flags) gives the
// same run and the same lane effects and reports. Every other run is
// unchanged, also by Spawn, whose reservation alone reads other runs; the
// daemon itself changes only by the end of a stop-all, whose effects are
// its verdict, for the CLI, and the exit. An event of a run the daemon no
// longer holds changes nothing. The inventory gives each run what it
// gives the run found alone, with admission as the whole inventory left
// it.
func (w *world) checkLane(before, after rv.Daemon, ev rv.Event, out []rv.Effect) {
	if inv, ok := ev.(rv.Inventoried); ok {
		w.checkInventory(before, after, inv, out)
		return
	}
	id := rv.RunOf(ev)
	if id == "" {
		return
	}
	r := before.Run(id)
	_, spawn := ev.(rv.Spawn)
	if r == nil && !spawn {
		if !sameDaemon(before, after) || len(out) != 0 {
			w.fail("I18: %T of %s, which the daemon no longer holds, changes it or returns %v", ev, id, out)
		}
		return
	}
	a, aok := find(after, id)
	if !spawn {
		solo := rv.Daemon{Mode: before.Mode, Runs: []rv.Run{*r}}
		soloOut := solo.Step(ev)
		b, bok := find(solo, id)
		if a != b || aok != bok || !slices.Equal(laneEffects(out), laneEffects(soloOut)) {
			w.fail("I18: %T of %s depends on another run:\n  %+v %v\n  %+v %v", ev, id, a, laneEffects(out), b, laneEffects(soloOut))
			return
		}
	}
	n := 0
	for _, o := range before.Runs {
		if o.ID == id {
			continue
		}
		if x, ok := find(after, o.ID); !ok || x != o {
			w.fail("I18: %T of %s changes run %s", ev, id, o.ID)
			return
		}
		n++
	}
	if len(after.Runs) != n+btoi(aok) || after.Mode != before.Mode {
		w.fail("I18: %T of %s changes the daemon", ev, id)
		return
	}
	if own := slices.DeleteFunc(slices.Clone(out), func(e rv.Effect) bool { return rv.RunOf(e) != "" }); len(own) > 0 {
		w.fail("I18: %T of %s gives the daemon's effects %v", ev, id, typeNames(own))
	}
}

// checkInventory is I18 at the inventory, which has no lane: each run it
// finds gets the run and the effects it would get found alone.
func (w *world) checkInventory(before, after rv.Daemon, e rv.Inventoried, out []rv.Effect) {
	for _, f := range e.Found {
		solo := rv.Daemon{Mode: before.Mode}
		soloOut := solo.Step(rv.Inventoried{Found: []rv.Found{f}})
		a, _ := find(after, f.ID)
		b, _ := find(solo, f.ID)
		if mine, alone := effectsOf(out, f.ID), effectsOf(soloOut, f.ID); a != b || !slices.Equal(mine, alone) {
			w.fail("I18: the inventory of %s depends on another run:\n  %+v %v\n  %+v %v", f.ID, a, mine, b, alone)
			return
		}
	}
}

// sameDaemon is whether two daemons are equal in every field.
func sameDaemon(a, b rv.Daemon) bool {
	return a.Mode == b.Mode && slices.Equal(a.Runs, b.Runs)
}

// effectsOf is the effects of run id's lane.
func effectsOf(out []rv.Effect, id string) []rv.Effect {
	return slices.DeleteFunc(slices.Clone(out), func(e rv.Effect) bool { return rv.RunOf(e) != id })
}

func typeNames(out []rv.Effect) []string {
	var s []string
	for _, e := range out {
		s = append(s, fmt.Sprintf("%T", e))
	}
	return s
}

func find(d rv.Daemon, id string) (rv.Run, bool) {
	if r := d.Run(id); r != nil {
		return *r, true
	}
	return rv.Run{}, false
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// laneEffects drops the daemon's own effects (the end of a stop-all).
func laneEffects(out []rv.Effect) []rv.Effect {
	return slices.DeleteFunc(slices.Clone(out), func(e rv.Effect) bool { return rv.RunOf(e) == "" })
}

// checkStale is I22: what a run may still receive from a wait it left, or
// from a connection it no longer holds, changes nothing. After a step of
// a run's lane, each timer the step disarmed carries an older wait number
// than the run's, so no later wait can arm it again; and a copy of the
// daemon fed a result or timer of an older wait, a frame of another
// connection, a timer not armed now or a spawn job event after the job
// stays as it is and returns nothing (a stale Dialed with a connection
// returns its close). An older wait number stands for every one, since
// numbers are compared only for equality.
func (w *world) checkStale(before, after rv.Daemon, ev rv.Event) {
	id := rv.RunOf(ev)
	r := after.Run(id)
	if id == "" {
		return
	}
	if r == nil {
		w.checkRetired(before, after, id)
		return
	}
	armed := laneTimers(after, id)
	for _, t := range laneTimers(before, id) {
		if op, ok := waitOf(t); ok && op >= r.Op && !slices.Contains(armed, t) {
			w.fail("I22: %T of %s leaves a wait whose %T keeps number %d", ev, id, t, op)
			return
		}
	}
	l := rv.Lane{Run: id}
	old := rv.Try{Lane: l, Op: r.Op - 1}
	other := rv.On{Lane: l, Conn: r.Conn() + 1}
	cur := r.Op
	probes := []rv.Event{
		rv.Probed{Try: old, Inputs: rv.Inputs{Lock: rv.LockFree, FilesOK: true}},
		rv.Dialed{Try: old}, rv.Dialed{Try: old, Conn: other.Conn},
		rv.Deadline{Try: old}, rv.Redial{Try: old}, rv.Backoff{Try: old}, rv.Retry{Try: old},
		rv.StatusFrame{On: other, Status: core.Status{Proto: core.Proto, ID: id}},
		rv.ErrorFrame{On: other, Version: true},
		rv.AckFrame{On: other, N: r.Sig.N, Result: core.Delivered},
		rv.EOF{On: other},
	}
	for _, t := range []rv.Event{rv.Deadline{Try: rv.Try{Lane: l, Op: cur}}, rv.Redial{Try: rv.Try{Lane: l, Op: cur}},
		rv.Backoff{Try: rv.Try{Lane: l, Op: cur}}, rv.StartTimeout{Lane: l}, rv.Retry{Try: rv.Try{Lane: l, Op: cur}}} {
		if !slices.Contains(armed, t) {
			probes = append(probes, t)
		}
	}
	if r.Kind != rv.Launched {
		probes = append(probes, rv.ChildExited{Lane: l})
	}
	for _, p := range probes {
		c := after.Clone()
		got := c.Step(p)
		var want []rv.Effect
		if d, ok := p.(rv.Dialed); ok && d.Conn != 0 {
			want = []rv.Effect{rv.CloseConn{Lane: l, Conn: d.Conn}}
		}
		if x, _ := find(c, id); x != *r || c.Mode != after.Mode || !slices.Equal(got, want) {
			w.fail("I22: a stale %T%+v changes %s or returns %v", p, p, id, got)
			return
		}
	}
}

// checkRetired is I22 for a run the step released: a timer, frame or
// result it may still receive changes nothing in the whole daemon and
// returns nothing.
func (w *world) checkRetired(before, after rv.Daemon, id string) {
	r := before.Run(id)
	if r == nil {
		return
	}
	l := rv.Lane{Run: id}
	t := rv.Try{Lane: l, Op: r.Op}
	on := rv.On{Lane: l, Conn: r.Conn()}
	for _, p := range []rv.Event{
		rv.Deadline{Try: t}, rv.Redial{Try: t}, rv.Backoff{Try: t}, rv.Retry{Try: t}, rv.StartTimeout{Lane: l}, rv.ChildExited{Lane: l},
		rv.Probed{Try: t, Inputs: rv.Inputs{Lock: rv.LockFree, FilesOK: true}}, rv.Dialed{Try: t},
		rv.StatusFrame{On: on, Status: core.Status{Proto: core.Proto, ID: id}}, rv.EOF{On: on},
		rv.AckFrame{On: on, N: r.Sig.N, Result: core.Delivered}, rv.ReadyCreated{Lane: l, OK: true},
		rv.LogRead{Lane: l}, rv.SettledCreated{Lane: l, OK: true}, rv.Fired{Lane: l},
	} {
		c := after.Clone()
		if got := c.Step(p); !sameDaemon(c, after) || len(got) != 0 {
			w.fail("I22: a late %T%+v of released %s changes the daemon or returns %v", p, p, id, got)
			return
		}
	}
}

// laneTimers is what Timers lists for run id.
func laneTimers(d rv.Daemon, id string) []rv.Event {
	return slices.DeleteFunc(d.Timers(), func(t rv.Event) bool { return rv.RunOf(t) != id })
}

// waitOf is the wait number a timer carries, if it is a wait's.
func waitOf(t rv.Event) (uint32, bool) {
	switch t := t.(type) {
	case rv.Deadline:
		return t.Op, true
	case rv.Redial:
		return t.Op, true
	case rv.Backoff:
		return t.Op, true
	case rv.Retry:
		return t.Op, true
	}
	return 0, false
}
