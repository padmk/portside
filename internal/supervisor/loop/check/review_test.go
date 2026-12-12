package check

import (
	"slices"
	"strings"
	"testing"

	"github.com/padmk/portside/internal/shim/core"
	"github.com/padmk/portside/internal/supervisor/loop"
	rv "github.com/padmk/portside/internal/supervisor/runview"
)

// TestReview holds the scripted traces of the loop's first review: each
// failed before its fix.
func TestReview(t *testing.T) {
	for _, c := range []struct {
		name string
		run  func(*world)
	}{
		{"the shutdown's deadline answers while a save is held", reviewDeadlineSaveHeld},
		{"a stop whose run ended unsettled is answered at its deadline", reviewEndKnown},
		{"Close keeps its effects' resources after its wait", reviewCloseKeepsOwnership},
		{"a dial whose run is gone is closed", reviewStaleDial},
		{"a reboot keeps the intent and the budget", reviewReboot},
		{"a release hands the name to the next run of it", reviewTwoDirs},
		{"a later stop never repeats an executed rung", reviewRepeatedRung},
		{"a start is not answered for a child that exited", reviewDeadChild},
		{"a due deadline comes before the reproof", reviewDueFirst},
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

// ladderWait is a stop's deadline for a server with the default grace.
const ladderWait = loop.DefaultGrace + loop.TermWait + loop.KillWait + loop.StopMargin

// carry carries out the first outstanding effect h matches and returns
// its result, which the script delivers later.
func (w *world) carry(h hold) loop.Event {
	for _, id := range w.outOrder {
		if h(w.out[id]) {
			e := w.remove(id)
			w.log("carry out %s", describe(e))
			return w.exec(e, 0)
		}
	}
	w.fail("script: no effect to carry out")
	return nil
}

// loseConn ends the run's connections with everything in flight lost.
func (w *world) loseConn(run string) {
	for _, id := range w.connIDs() {
		if c := w.conns[id]; c.run == run && c.open {
			c.frames = []rv.Event{rv.EOF{On: rv.On{Lane: rv.Lane{Run: run}, Conn: id}}}
		}
	}
}

func (w *world) noReply(wt loop.WaiterID) {
	if w.waiters[wt].replies != 0 {
		w.fail("script: waiter %d answered too early: %+v", wt, w.waiters[wt].outcome)
	}
}

func reviewDeadlineSaveHeld(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	w.runOf("a").stubborn = 3
	stop := w.request("stop", "a")
	w.runAll(saves)
	shut := w.request("shutdown", "")
	w.fire(ladderWait + loop.ShutdownMargin)
	w.expect(stop, loop.NotStopped)
	w.expect(shut, loop.SaveFailed)
	w.runAll(nil)
}

func reviewEndKnown(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	stop := w.request("stop", "a")
	w.runAll(runEffectOf[rv.ReadLog](""))
	w.fire(ladderWait)
	w.expect(stop, loop.NotStopped)
	w.runAll(nil)
}

func reviewCloseKeepsOwnership(w *world) {
	w.request("start", "a")
	w.runAll(stageOf(""))
	cl := w.request("close", "")
	w.fire(loop.CloseWait)
	w.expect(cl, loop.Failed)
	w.take(stageOf(""), 0)
	w.runAll(nil)
	if !w.st.Closed() {
		w.fail("review: Close did not finish once its effects answered")
	}
	w.checkClosed()
}

func reviewStaleDial(w *world) {
	w.request("start", "b")
	w.runAll(runEffectOf[rv.Dial](""))
	d := w.runOf("b")
	res := w.carry(runEffectOf[rv.Dial](""))
	w.childEnds(d, 0, 1000)
	w.runAll(nil)
	w.step(res)
	w.runAll(nil)
	w.request("shutdown", "")
	w.runAll(nil)
	w.request("close", "")
	w.runAll(nil)
	w.checkClosed()
}

func reviewReboot(w *world) {
	w.request("start", "b")
	w.runAll(nil)
	w.reboot()
	w.runAll(nil)
	if d := w.runOf("b"); d == nil || !d.alive {
		w.fail("review: b was not restored after the reboot")
	}
	for _, e := range w.disk.Servers {
		if e.Crashes != 0 || e.Retries != 0 {
			w.fail("review: the reboot counted as a failure: %+v", e)
		}
	}
	if len(w.hooks) != 0 {
		w.fail("review: the reboot fired hooks: %v", w.hooks)
	}
}

func reviewTwoDirs(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	a1 := w.runOf("a")
	w.childEnds(a1, 1, 1000)
	w.runAll(nil)
	w.fire(loop.RestartDelay)
	w.runAll(nil)
	a2 := w.runOf("a")
	if a2 == nil || a2 == a1 || !a2.alive {
		w.fail("script: a did not restart")
		return
	}
	// The older directory comes back without its receipt.
	a1.settled, a1.state = false, published
	w.down()
	w.boot()
	w.runAll(runEffectOf[rv.ReadLog](a1.id)) // the successor is held first
	w.runAll(nil)
	if !a2.alive || len(a2.sigs) != 0 {
		w.fail("review: the successor %s was signalled: %v", a2.id, a2.sigs)
	}
	if !slices.Contains(w.disk.Wanted, w.recordOf("a")) {
		w.fail("review: a is no longer wanted")
	}
	w.checkLive()
}

func reviewRepeatedRung(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	a := w.runOf("a")
	a.stubborn = 1
	w.request("stop", "a")
	w.runAll(writes)
	w.take(writes, 0) // SIGINT runs; the child survives it
	w.loseConn(a.id)  // its ack and status are lost
	w.runAll(runEffectOf[rv.ProbeRun](""))
	w.fire(ladderWait)
	w.request("stop", "a")
	w.runAll(nil)
	if !slices.Equal(a.sigs, []core.Sig{core.SigInt, core.SigTerm}) {
		w.fail("review: the shim executed %v, want SIGINT then SIGTERM", a.sigs)
	}
}

func reviewDeadChild(w *world) {
	w.request("start", "b")
	w.runAll(nil)
	d := w.runOf("b")
	w.childEnds(d, 1, 1000)
	w.deliver(w.firstFrame()) // the exit status, before the end of file
	st := w.request("start", "b")
	w.noReply(st)
	w.runAll(nil)
	w.expect(st, loop.Failed)
}

func reviewDueFirst(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	a := w.runOf("a")
	w.dropConn(a.id)
	w.runAll(runEffectOf[rv.ProbeRun](""))
	w.request("stop", "a")
	w.now += ladderWait
	for id := w.dueTimer(); id != 0; id = w.dueTimer() {
		w.answer(id, 0) // due timers, the stop's deadline among them, come first
	}
	w.runAll(nil)
	if len(a.sigs) != 0 || !a.alive {
		w.fail("review: a signal reached %s after its stop's deadline: %v", a.id, a.sigs)
	}
}
