package check

import (
	"slices"
	"strings"
	"testing"

	"github.com/padmk/portside/internal/shim/core"
	"github.com/padmk/portside/internal/supervisor/loop"
	rv "github.com/padmk/portside/internal/supervisor/runview"
)

// TestWitness runs the scripted traces of the review's findings H1 to H5
// and of the startup rule. Each fails when the structural rule that
// closes its finding is removed (TestMutants).
func TestWitness(t *testing.T) {
	for _, c := range []struct {
		name string
		run  func(*world)
	}{
		{"H1", witnessH1},
		{"H2", witnessH2},
		{"H3", witnessH3},
		{"H4", witnessH4},
		{"H5", witnessH5},
		{"startup", witnessStartup},
		{"budget", witnessBudget},
		{"hooks", witnessHooks},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(1, defs)
			w.calm = true
			w.script(c.run)
			if w.bad != "" {
				t.Fatalf("%s\n%s", w.bad, strings.Join(w.trace, "\n"))
			}
		})
	}
}

// hold matches effects a script keeps outstanding.
type hold func(loop.Effect) bool

// stageOf holds a staging of run ("" for any run).
func stageOf(run string) hold {
	return func(e loop.Effect) bool {
		x, ok := e.(loop.Stage)
		return ok && (run == "" || x.Run == run)
	}
}

func runEffectOf[T rv.Effect](run string) hold {
	return func(e loop.Effect) bool {
		x, ok := e.(loop.RunEffect)
		if !ok {
			return false
		}
		_, is := x.E.(T)
		return is && (run == "" || rv.RunOf(x.E) == run)
	}
}

func saves(e loop.Effect) bool {
	_, ok := e.(loop.Save)
	return ok
}

func either(hs ...hold) hold {
	return func(e loop.Effect) bool {
		return slices.ContainsFunc(hs, func(h hold) bool { return h(e) })
	}
}

// runAll answers every outstanding effect but timers and the held ones,
// and delivers every frame and parked result, until nothing is left.
func (w *world) runAll(h hold) {
	for range 5000 {
		if w.bad != "" {
			return
		}
		if len(w.parkedOrder) > 0 {
			w.deliverParked(w.parkedOrder[0])
			continue
		}
		did := false
		for _, id := range w.outOrder {
			e := w.out[id]
			if _, timer := e.(loop.Arm); timer || (h != nil && h(e)) {
				continue
			}
			w.answer(id, 0)
			did = true
			break
		}
		if did {
			continue
		}
		if id := w.firstFrame(); id != 0 {
			w.deliver(id)
			continue
		}
		if len(w.misc) > 0 {
			w.deliverMisc()
			continue
		}
		return
	}
	w.fail("script: runAll did not finish")
}

// take answers the first outstanding effect h matches.
func (w *world) take(h hold, variant int) {
	for _, id := range w.outOrder {
		if h(w.out[id]) {
			w.answer(id, variant)
			return
		}
	}
	w.fail("script: no effect to take")
}

// fire fires the first timer of length after.
func (w *world) fire(after loop.Duration) {
	w.take(func(e loop.Effect) bool { a, ok := e.(loop.Arm); return ok && a.After == after }, 0)
}

func (w *world) runOf(server string) *dir {
	var found *dir
	for _, id := range w.dirIDs() {
		if d := w.dirs[id]; d.server == server && d.state == published {
			found = d
		}
	}
	return found
}

func (w *world) expect(wt loop.WaiterID, kind loop.OutcomeKind) {
	if got := w.waiters[wt]; got.replies != 1 || got.outcome.Kind != kind {
		w.fail("script: waiter %d has %d replies, outcome %+v, want kind %d", wt, got.replies, got.outcome, kind)
	}
}

// witnessH1: an exit applied while an older save is in flight is not
// certified by that save; the save that carries its key also carries its
// history and retry decision, also as the final save after a regular
// one; the next daemon replays it with no hook and restores the server.
func witnessH1(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	a := w.runOf("a")
	w.request("start", "b") // its save stays in flight
	w.childEnds(a, 1, 1000)
	w.runAll(saves)
	w.take(saves, saveOK) // the older save: it does not carry a's key
	w.runAll(saves)       // nothing may settle a yet
	w.request("shutdown", "")
	w.fire(loop.ShutdownMargin)
	w.runAll(saves)
	w.take(saves, saveOK) // the regular save with a's key, ahead of the final
	w.runAll(saves)
	w.take(saves, saveOK) // the final save
	w.runAll(nil)
	if w.bad != "" {
		return
	}
	if i := slices.IndexFunc(w.disk.Servers, func(e loop.ImageServer) bool { return e.Name == "a" }); i < 0 ||
		!slices.Contains(w.disk.Applied, a.id) || w.disk.Servers[i].Crashes != 1 || !w.disk.Servers[i].RestartPending ||
		!slices.Contains(w.disk.Wanted, w.recordOf("a")) {
		w.fail("H1: the final state file lacks a's key or its decision: %+v", *w.disk)
	}
	w.request("close", "")
	w.runAll(nil)
	w.down()
	w.boot()
	w.runAll(nil)
	if w.hooks[a.id] != 0 {
		w.fail("H1: the replayed exit of %s fired on_crash", a.id)
	}
	if r := w.runOf("a"); r == nil || !r.alive {
		w.fail("H1: a was not restored")
	}
}

// witnessH2: at the shutdown's deadline a Stop whose run still runs, a
// Start whose spawn job never answered (busy) and the Shutdown, whose final
// save was not written by then, get truthful answers at once.
func witnessH2(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	w.runOf("a").stubborn = 2
	stop := w.request("stop", "a")
	w.runAll(nil) // SIGINT is delivered, the child survives
	start := w.request("start", "b")
	w.runAll(stageOf("")) // b's spawn job does not answer
	shut := w.request("shutdown", "")
	w.fire(loop.DefaultGrace + loop.TermWait + loop.KillWait + loop.StopMargin + loop.ShutdownMargin)
	w.runAll(stageOf(""))
	w.expect(stop, loop.NotStopped)
	w.expect(start, loop.Busy)
	w.expect(shut, loop.SaveFailed)
}

// witnessH3: a Stop while the run's publication is in flight keeps the
// run's hold: the published run is stopped, the Stop is answered once it
// is gone, and a new Start gets a single run.
func witnessH3(w *world) {
	w.request("start", "a")
	w.runAll(runEffectOf[rv.Publish](""))
	stop := w.request("stop", "a")
	w.runAll(runEffectOf[rv.Publish](""))
	w.take(runEffectOf[rv.Publish](""), 0) // the rename happened before the Stop's cancel
	w.runAll(nil)
	w.expect(stop, loop.OK)
	w.checkLive()
	w.request("start", "a")
	w.runAll(nil)
	w.checkLive()
}

// witnessH4: a rung written on a session that ended before the shim
// read it is not sent again on the next session once its Stop's deadline
// passed; a later Stop ends the run, starting above the rung that was
// handed out (it may have run).
func witnessH4(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	a := w.runOf("a")
	stop := w.request("stop", "a")
	w.runAll(writes) // SIGINT is decided and handed out
	w.dropConn(a.id)
	w.deliver(w.firstFrame()) // the session ends first: the write finds it closed
	w.take(writes, 0)
	w.fire(ladderWait)
	w.expect(stop, loop.NotStopped)
	w.runAll(nil) // the reproof would send the request again
	if a.lastSig != 0 {
		w.fail("H4: the superseded SIGINT reached %s", a.id)
	}
	again := w.request("stop", "a")
	w.runAll(nil)
	w.expect(again, loop.OK)
	if a.alive || !slices.Equal(a.sigs, []core.Sig{core.SigTerm}) {
		w.fail("H4: the later Stop did not end %s with SIGTERM alone: %v", a.id, a.sigs)
	}
}

// witnessH5: Close against a spawn job at each of its effects: a staged
// run is discarded, a published one has its lock closed only after its
// rename answered, a launch already out finishes and is left alone.
func witnessH5(w *world) {
	w.request("start", "a")
	w.request("start", "b")
	w.runAll(either(stageOf(""), runEffectOf[rv.Publish]("")))
	w.take(stageOf("e1-2"), 0) // b is staged; a waits for its stage
	w.runAll(either(stageOf(""), runEffectOf[rv.Publish]("")))
	cl := w.request("close", "")
	w.runAll(either(stageOf(""), runEffectOf[rv.Publish]("")))
	w.take(runEffectOf[rv.Publish]("e1-2"), 0)
	w.take(stageOf("e1-1"), 0)
	w.runAll(nil)
	w.expect(cl, loop.OK)
	w.checkClosed()
	w.down()
	w.boot()
	w.runAll(runEffectOf[rv.Launch](""))
	cl = w.request("close", "")
	w.take(runEffectOf[rv.Launch](""), 0)
	w.runAll(nil)
	w.expect(cl, loop.OK)
	w.checkClosed()
}

// witnessStartup: a run found by the inventory holds its server's name
// before the restore decides, so the restore attaches it instead of
// spawning a second one.
func witnessStartup(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	w.down()
	w.boot()
	w.runAll(nil)
	w.checkLive()
}

// dropConn ends the run's connections from the shim's side.
func (w *world) dropConn(run string) {
	for _, id := range w.connIDs() {
		if c := w.conns[id]; c.run == run && c.open {
			c.frames = append(c.frames, rv.EOF{On: rv.On{Lane: rv.Lane{Run: run}, Conn: id}})
		}
	}
}

// crashAndRestart ends the server's run with a crash and lets time pass
// (its timers fire, stale ones of the run view among them) until a new
// run of it is up or no timer is left.
func (w *world) crashAndRestart(server string) {
	w.childEnds(w.runOf(server), 1, 1000)
	w.runAll(nil)
	for w.bad == "" {
		if d := w.runOf(server); d != nil && d.alive {
			return
		}
		fired := false
		for _, id := range w.outOrder {
			if _, ok := w.out[id].(loop.Arm); ok {
				w.answer(id, 0)
				fired = true
				break
			}
		}
		if !fired {
			return
		}
		w.runAll(nil)
	}
}

// witnessBudget: the retry budget of a round survives a detach and the
// next daemon's start: five restarts in all, then the server gives up.
func witnessBudget(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	for range 3 {
		w.crashAndRestart("a")
	}
	w.request("shutdown", "")
	w.runAll(nil)
	w.request("close", "")
	w.runAll(nil)
	w.down()
	w.boot()
	w.runAll(nil)
	for range 2 {
		w.crashAndRestart("a")
	}
	last := w.runOf("a")
	w.crashAndRestart("a")
	if !w.crashArmed["a"] || w.hooks[last.id] != 1 {
		w.fail("hooks: a was started again after its fifth restart, or its give-up fired no on_crash")
	}
}

// witnessHooks: on_crash fires once for a crash no restart follows, and
// not for one a restart follows.
func witnessHooks(w *world) {
	w.request("start", "b")
	w.runAll(nil)
	b := w.runOf("b")
	w.childEnds(b, 1, 1000)
	w.runAll(nil)
	if w.hooks[b.id] != 1 {
		w.fail("hooks: on_crash of %s fired %d times, want 1", b.id, w.hooks[b.id])
	}
	w.request("start", "a")
	w.runAll(nil)
	first := w.runOf("a")
	for range 5 {
		w.crashAndRestart("a")
	}
	last := w.runOf("a")
	w.childEnds(last, 1, 1000)
	w.runAll(nil)
	if w.hooks[first.id] != 0 || w.hooks[last.id] != 1 {
		w.fail("hooks: on_crash fired %d times for a restarted run and %d times for the last, want 0 and 1", w.hooks[first.id], w.hooks[last.id])
	}
}
