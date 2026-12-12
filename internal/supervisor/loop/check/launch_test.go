package check

import (
	"strings"
	"testing"

	"github.com/padmk/portside/internal/shim/core"
	"github.com/padmk/portside/internal/supervisor/loop"
	rv "github.com/padmk/portside/internal/supervisor/runview"
)

// TestLaunch holds the scripts of a run's launch reservation: what the
// loop does with a run whose start was cut, a fork that is proven after
// its stop was answered, and the staged directory of a cut start.
func TestLaunch(t *testing.T) {
	for _, c := range []struct {
		name string
		defs []loop.ServerDef
		run  func(*world)
	}{
		{"portless starts can both reserve a run", []loop.ServerDef{srv("a", 0), srv("b", 0)}, launchPortless},
		{"a Stop before publication discards the staged directory", []loop.ServerDef{srv("a", 1)}, launchCutStage("stop")},
		{"a shutdown before publication discards the staged directory", []loop.ServerDef{srv("a", 1)}, launchCutStage("shutdown")},
		{"a fork proven after its stop's deadline gets its own ladder", []loop.ServerDef{srv("a", 1)}, launchLateFork},
		{"a Stop by the name of a removed server reaches its live run", []loop.ServerDef{srv("a", 1)}, launchNamedStop},
		{"a publication answer after a removal never launches", []loop.ServerDef{srv("a", 1)}, launchPublishAfterRemoval},
		{"a staged directory is discarded before its name is released", []loop.ServerDef{srv("a", 1)}, launchReleaseAfterDiscard},
		{"a Stop after its answer continues the ladder from its last rung", []loop.ServerDef{srv("a", 1)}, launchFreshStop},
		{"a fresh Stop sends a SIGKILL the shim never confirmed", []loop.ServerDef{srv("a", 1)}, launchUnconfirmedKill},
		{"a publication answered after a shutdown never forks", []loop.ServerDef{srv("a", 1)}, launchForkAfterAdmission("shutdown")},
		{"a publication answered after a stop-all never forks", []loop.ServerDef{srv("a", 1)}, launchForkAfterAdmission("shutdown-all")},
		{"a cut directory is discarded and a fork after an update is refused", []loop.ServerDef{srv("a", 1)}, launchCutDirectories},
		{"a Stop during a publication retires the directory and releases the name", []loop.ServerDef{srv("a", 1)}, launchStopDuringPublish},
		{"a removed server's live run is signalled at once", []loop.ServerDef{srv("a", 1)}, launchRemovedLive},
		{"a published directory of a removed server is retired before its name is released", []loop.ServerDef{srv("a", 1)}, launchRetireSucceeds},
		{"a directory that cannot be retired is shown and released", []loop.ServerDef{srv("a", 1)}, launchRetireFails},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(1, c.defs)
			w.calm = true
			w.script(c.run)
			if w.bad != "" {
				t.Fatalf("%s\n%s", w.bad, strings.Join(w.trace, "\n"))
			}
		})
	}
}

// discardOf holds a Discard of run ("" for any run).
func discardOf(run string) hold {
	return func(e loop.Effect) bool {
		x, ok := e.(loop.Discard)
		return ok && (run == "" || x.Run == run)
	}
}

func publishOf(run string) hold {
	return func(e loop.Effect) bool {
		x, ok := e.(loop.Publish)
		return ok && (run == "" || x.Run == run)
	}
}

func forkOf(run string) hold {
	return func(e loop.Effect) bool {
		x, ok := e.(loop.Fork)
		return ok && (run == "" || x.Run == run)
	}
}

func launchPortless(w *world) {
	a := w.request("start", "a")
	b := w.request("start", "b")
	w.runAll(nil)
	w.expect(a, loop.OK)
	w.expect(b, loop.OK)
}

// A Stop or shutdown delivered before staging answers must cut a start
// without emitting even the rename.
func launchCutStage(kind string) func(*world) {
	return func(w *world) {
		start := w.request("start", "a")
		w.runAll(stageOf(""))
		stage := w.mustHold(stageOf(""), "staging")
		if stage == 0 {
			return
		}
		run := w.out[stage].(loop.Stage).Run
		if kind == "stop" {
			w.request(kind, "a")
		} else {
			w.request(kind, "")
		}
		o := w.stepOut(w.carry(stageOf(run)))
		w.expectDiscard(o, run)
		if effectIn(o, publishOf(run)) {
			w.fail("script: %s published a cancelled run", kind)
		}
		w.runAll(nil)
		if kind == "stop" {
			w.expect(start, loop.Withdrawn)
		} else {
			w.expect(start, loop.Busy)
		}
	}
}

// launchLateFork: the server is removed while its shim is forked but its
// session is not proven. The stop is answered at its deadline, and the
// session proven afterwards is signalled by a ladder of its own until the
// shim is gone.
func launchLateFork(w *world) {
	w.request("start", "a")
	w.runAll(runEffectOf[rv.Dial](""))
	d := w.runOf("a")
	if d == nil {
		w.fail("script: no run of a was forked")
		return
	}
	w.raw("reload", "", func(id loop.WaiterID) loop.Event { return w.reloadTo(id, nil, loop.Rename{}, "") })
	w.fire(ladderWait)
	w.runAll(runEffectOf[rv.Dial](""))
	w.runAll(nil)
	w.until(func() bool { return !d.alive })
	if d.alive {
		w.fail("script: a fork proven after its stop's deadline was never signalled")
	}
}

// launchNamedStop: a Stop by the name of a removed server finds its live
// run, so it is answered by that run's stop, not as an unknown server.
func launchNamedStop(w *world) {
	w.request("start", "a")
	w.runAll(runEffectOf[rv.Dial](""))
	w.raw("reload", "", func(id loop.WaiterID) loop.Event { return w.reloadTo(id, nil, loop.Rename{}, "") })
	st := w.request("stop", "a")
	if wt := w.waiters[st]; wt.replies != 0 {
		w.fail("script: a Stop of a removed server's live run was answered at once: %+v", wt.outcome)
		return
	}
	w.fire(ladderWait)
	w.expect(st, loop.NotStopped)
	w.runAll(nil)
}

// launchPublishAfterRemoval: the directory is published after its server
// was removed; the publication must not launch the run.
func launchPublishAfterRemoval(w *world) {
	w.request("start", "a")
	w.runAll(publishOf(""))
	pub := w.mustHold(publishOf(""), "publish")
	if pub == 0 {
		return
	}
	run := w.out[pub].(loop.Publish).Run
	w.raw("reload", "", func(id loop.WaiterID) loop.Event { return w.reloadTo(id, nil, loop.Rename{}, "") })
	o := w.stepOut(w.carry(publishOf("")))
	w.expectAccepted(o, pub, "the publication")
	if effectIn(o, forkOf(run)) {
		w.fail("script: a publication answer after the removal of a launched %s", run)
	}
	w.runAll(nil)
}

// launchReleaseAfterDiscard: a staged directory of a removed server is
// discarded; its name stays reserved until the discard has answered.
func launchReleaseAfterDiscard(w *world) {
	w.request("start", "a")
	w.runAll(stageOf(""))
	stage := w.mustHold(stageOf(""), "staging")
	if stage == 0 {
		return
	}
	run := w.out[stage].(loop.Stage).Run
	w.raw("reload", "", func(id loop.WaiterID) loop.Event { return w.reloadTo(id, nil, loop.Rename{}, "") })
	w.stepOut(w.carry(stageOf("")))
	discard := w.mustHold(discardOf(run), "discard")
	if discard == 0 {
		return
	}
	if _, ok := w.st.Run(run); !ok {
		w.fail("script: the run %s was released before its staged directory was discarded", run)
	}
	w.runAll(nil)
	if _, ok := w.st.Run(run); ok {
		w.fail("script: the run %s was not released after its staged directory was discarded", run)
	}
}

// launchFreshStop: a stop's SIGINT was executed, then the connection to the
// shim was lost and the stop was answered at its deadline while the session
// was not proven. The session proven again keeps no signal of that stop; a
// Stop asked afterwards continues the ladder with SIGTERM.
func launchFreshStop(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	d := w.runOf("a")
	d.stubborn = 1 // SIGINT is survived, SIGTERM is not
	first := w.request("stop", "a")
	w.runAll(nil)
	w.dropConn(d.id)
	w.runAll(runEffectOf[rv.ProbeRun](""))
	w.at(w.now + ladderWait)
	w.expect(first, loop.NotStopped)
	w.runAll(nil)
	if len(d.sigs) != 1 {
		w.fail("script: the signals %v were sent after the stop's deadline, while the session was lost", d.sigs)
	}
	w.request("stop", "a")
	w.runAll(nil)
	w.until(func() bool { return !d.alive })
	if d.alive {
		w.fail("script: a Stop after its deadline sent no further signal")
	}
	if !sigsInclude(d, core.SigTerm) {
		w.fail("script: the signals %v do not continue the ladder with SIGTERM", d.sigs)
	}
}

func sigsInclude(d *dir, sig core.Sig) bool {
	for _, s := range d.sigs {
		if s == sig {
			return true
		}
	}
	return false
}

func effectIn(o loop.Out, h hold) bool {
	for _, e := range o.Effects {
		if h(e) {
			return true
		}
	}
	return false
}

// viewShows says the record of name shows note.
func viewShows(views []loop.View, name, note string) bool {
	for _, v := range views {
		if v.Name == name && strings.Contains(v.Note, note) {
			return true
		}
	}
	return false
}

// launchStopDuringPublish: a Stop arrives while the directory's rename is
// out. The directory is retired, its lock released, and the name released,
// so nothing is left holding the server's name.
func launchStopDuringPublish(w *world) {
	w.request("start", "a")
	w.runAll(publishOf(""))
	pub := w.mustHold(publishOf(""), "publish")
	if pub == 0 {
		return
	}
	run := w.out[pub].(loop.Publish).Run
	d := w.dirs[run]
	stop := w.request("stop", "a")
	if _, ok := w.st.Run(run); !ok {
		w.fail("script: Stop released the name before publication answered")
		return
	}
	w.stepOut(w.carry(publishOf(""))) // the publication answers OK
	w.runAll(retireOf(run))
	if _, ok := w.st.Run(run); !ok || w.idOf(retireOf(run)) == 0 || w.waiters[stop].replies != 0 {
		w.fail("script: Stop released the name or answered before retirement")
	}
	w.runAll(nil)
	w.expect(stop, loop.OK)
	if _, ok := w.st.Run(run); ok {
		w.fail("script: the run %s still holds its name after its publication was cut by a Stop", run)
	}
	if d != nil && d.state == published {
		w.fail("script: the directory of %s stayed published after a Stop cut its start", run)
	}
	w.expectReleased(run)
}

// launchRemovedLive: a live run whose server is removed is signalled at
// once, without waiting for a later report of its session.
func launchRemovedLive(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	d := w.runOf("a")
	w.raw("reload", "", func(id loop.WaiterID) loop.Event { return w.reloadTo(id, nil, loop.Rename{}, "") })
	w.runAll(nil)
	if !sigsInclude(d, core.SigInt) {
		w.fail("script: the live run of a removed server got no signal: %v", d.sigs)
	}
}

// launchUnconfirmedKill: the shim executes SIGINT and SIGTERM. The SIGKILL
// is handed out while the connection breaks, so the shim never takes it.
// The stop answers at its deadline; a Stop asked afterwards sends the
// SIGKILL again, since its rung was never confirmed.
func launchUnconfirmedKill(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	d := w.runOf("a")
	d.stubborn = 2 // SIGINT and SIGTERM are survived
	first := w.request("stop", "a")
	w.runAll(nil)                   // SIGINT executed, survived
	w.at(w.now + loop.DefaultGrace) // the grace after SIGINT: SIGTERM handed out
	w.runAll(nil)                   // SIGTERM executed, survived
	w.at(w.now + loop.TermWait)     // the wait after SIGTERM: SIGKILL handed out
	w.dropConn(d.id)
	// The session ends first, and stays down past the deadline: the SIGKILL
	// write is held, and so is the probe that would reconnect.
	w.runAll(either(writes, runEffectOf[rv.ProbeRun]("")))
	w.at(w.now + ladderWait)
	w.expect(first, loop.NotStopped)
	w.runAll(nil) // the held write finds its connection closed
	if !d.alive {
		w.fail("script: the run %s ended before a Stop asked for it again", d.id)
	}
	w.request("stop", "a")
	w.runAll(nil)
	w.until(func() bool { return !d.alive })
	if d.alive || !sigsInclude(d, core.SigKill) {
		w.fail("script: a Stop after the broken connection did not send SIGKILL, signals %v", d.sigs)
	}
}

// launchForkAfterAdmission: an update (shutdown) or a stop-all begins while
// a publication is out. Its answer must not dispatch a fork: the directory
// is retired, the name released, and nothing is forked.
func launchForkAfterAdmission(kind string) func(*world) {
	return func(w *world) { forkAfterAdmission(w, kind) }
}

// forkAfterAdmission is launchForkAfterAdmission's script on w.
func forkAfterAdmission(w *world, kind string) {
	{
		start := w.request("start", "a")
		w.runAll(publishOf(""))
		pub := w.mustHold(publishOf(""), "publish")
		if pub == 0 {
			return
		}
		run := w.out[pub].(loop.Publish).Run
		w.request(kind, "")
		o := w.stepOut(w.carry(publishOf(""))) // the publication answers OK
		w.expectAccepted(o, pub, "the publication")
		if effectIn(o, forkOf(run)) {
			w.fail("script: a publication answered after %s dispatched a fork of %s", kind, run)
		}
		retired := w.stepOut(w.carry(retireOf(run)))
		if w.waiters[start].replies != 1 || w.waiters[start].outcome.Kind != loop.Busy || retired.Accepted == 0 {
			w.fail("script: the cut start did not answer busy at retirement")
		}
		w.runAll(nil)
		if d := w.dirs[run]; d != nil && d.shim {
			w.fail("script: %s was forked after %s", run, kind)
		}
		if d := w.dirs[run]; d != nil && d.state == published {
			w.fail("script: the directory of %s stayed published after %s refused its fork", run, kind)
		}
	}
}

// launchCutDirectories: a staged directory cut by a removal is discarded, and
// the name is released only after that; then a publication answered after an
// update retires its directory and forks nothing.
func launchCutDirectories(w *world) {
	launchReleaseAfterDiscard(w)
	if w.bad != "" {
		return
	}
	w.raw("reload", "", func(id loop.WaiterID) loop.Event {
		return w.reloadTo(id, []loop.ServerDef{srv("a", 1)}, loop.Rename{}, "")
	})
	forkAfterAdmission(w, "shutdown")
}
