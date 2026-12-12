package check

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/padmk/portside/internal/supervisor/loop"
	rv "github.com/padmk/portside/internal/supervisor/runview"
)

// TestAnswers holds the scripts of the answer contract: a result that is
// not the answer its effect expects is ignored and leaves the effect
// outstanding, and the resource a result hands over is disposed of when
// its run left the run view.
func TestAnswers(t *testing.T) {
	for _, c := range []struct {
		name string
		run  func(*world)
	}{
		{"a result of the wrong kind is ignored", answerWrongKind},
		{"a probe or dial answer of another run or attempt is ignored", answerWrongAttempt},
		{"a probe answer of another attempt is ignored", answerWrongProbe},
		{"a timer is answered only by Fired", answerWrongTimer},
		{"an answer in a frame is not applied", answerInFrame},
		{"a staged directory returning after a drop is discarded", answerStagedAfterDrop},
		{"a staged directory returning after Close is discarded", answerStagedAfterClose},
		{"a dial returning after Close is closed", answerDialAfterClose},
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

// idOf returns the outstanding effect h matches, 0 for none.
func (w *world) idOf(h hold) loop.EffectID {
	for _, id := range w.outOrder {
		if h(w.out[id]) {
			return id
		}
	}
	return 0
}

// expectIgnored fails when the step applied a result it must ignore.
func (w *world) expectIgnored(o loop.Out, what string) {
	if o.Accepted != 0 {
		w.fail("script: %s was applied to #%d", what, o.Accepted)
	}
}

// expectAccepted fails unless the step applied the result of effect id.
func (w *world) expectAccepted(o loop.Out, id loop.EffectID, what string) {
	if o.Accepted != id {
		w.fail("script: %s was not applied to #%d (applied %d)", what, id, o.Accepted)
	}
}

// mustHold returns the outstanding effect h matches, failing when none is.
func (w *world) mustHold(h hold, what string) loop.EffectID {
	id := w.idOf(h)
	if id == 0 {
		w.fail("script: no %s outstanding", what)
	}
	return id
}

func isTimer(e loop.Effect) bool {
	_, ok := e.(loop.Arm)
	return ok
}

// resultOf returns the event a carried-out effect answered with.
func resultOf(e loop.Event) rv.Event {
	r, ok := e.(loop.RunResult)
	if !ok {
		return nil
	}
	return r.Ev
}

// answerWrongKind: a dial waits for its own result; results of other kinds
// and a timer's Fired for it are ignored.
func answerWrongKind(w *world) {
	w.request("start", "b")
	w.runAll(runEffectOf[rv.Dial](""))
	id := w.mustHold(runEffectOf[rv.Dial](""), "dial")
	if id == 0 {
		return
	}
	lane := rv.Lane{Run: rv.RunOf(w.out[id].(loop.RunEffect).E)}
	for _, ev := range []loop.Event{
		loop.RunResult{ID: id},
		loop.RunResult{ID: id, Ev: rv.Staged{Lane: lane, OK: true}},
		loop.RunResult{ID: id, Ev: rv.Probed{Try: rv.Try{Lane: lane}}},
		loop.Fired{ID: id},
		loop.Saved{ID: id},
	} {
		w.expectIgnored(w.stepOut(ev), fmt.Sprintf("%T", ev))
	}
	w.expectAccepted(w.stepOut(w.carry(runEffectOf[rv.Dial](""))), id, "the dial's result")
	w.runAll(nil)
}

// answerWrongAttempt: a dial answer numbered for another wait, or for
// another run, is ignored.
func answerWrongAttempt(w *world) {
	w.request("start", "b")
	w.runAll(runEffectOf[rv.Dial](""))
	id := w.mustHold(runEffectOf[rv.Dial](""), "dial")
	if id == 0 {
		return
	}
	d := w.out[id].(loop.RunEffect).E.(rv.Dial)
	w.expectIgnored(w.stepOut(loop.RunResult{ID: id, Ev: rv.Dialed{Try: rv.Try{Lane: d.Lane, Op: d.Op + 1}, Conn: 77}}), "a dial of another attempt")
	w.expectIgnored(w.stepOut(loop.RunResult{ID: id, Ev: rv.Dialed{Try: rv.Try{Lane: rv.Lane{Run: "other"}, Op: d.Op}, Conn: 78}}), "a dial of another run")
	w.expectAccepted(w.stepOut(w.carry(runEffectOf[rv.Dial](""))), id, "the dial's result")
	w.runAll(nil)
}

// answerWrongProbe: after a reboot the daemon probes the run it finds, and
// a probe answer numbered for another attempt is ignored.
func answerWrongProbe(w *world) {
	w.request("start", "b")
	w.runAll(nil)
	w.reboot()
	w.runAll(runEffectOf[rv.ProbeRun](""))
	id := w.mustHold(runEffectOf[rv.ProbeRun](""), "probe")
	if id == 0 {
		return
	}
	p := w.out[id].(loop.RunEffect).E.(rv.ProbeRun)
	w.expectIgnored(w.stepOut(loop.RunResult{ID: id, Ev: rv.Probed{Try: rv.Try{Lane: p.Lane, Op: p.Op + 1}}}), "a probe of another attempt")
	w.expectAccepted(w.stepOut(w.carry(runEffectOf[rv.ProbeRun](""))), id, "the probe's result")
	w.runAll(nil)
}

// answerWrongTimer: a timer is answered only by Fired; a result of another
// kind leaves it armed, and its Fired then applies.
func answerWrongTimer(w *world) {
	w.request("start", "b")
	w.runAll(runEffectOf[rv.Dial](""))
	dial := w.mustHold(runEffectOf[rv.Dial](""), "dial")
	id := w.mustHold(isTimer, "timer")
	if dial == 0 || id == 0 {
		return
	}
	lane := rv.Lane{Run: rv.RunOf(w.out[dial].(loop.RunEffect).E)}
	w.expectIgnored(w.stepOut(loop.RunResult{ID: id, Ev: rv.Dialed{Try: rv.Try{Lane: lane}}}), "a dial answering a timer")
	w.expectIgnored(w.stepOut(loop.RunResult{ID: id}), "a nil answer to a timer")
	w.expectIgnored(w.stepOut(loop.Saved{ID: id}), "a save answering a timer")
	w.remove(id)
	w.expectAccepted(w.stepOut(loop.Fired{ID: id}), id, "the timer")
	w.runAll(nil)
}

// answerInFrame: a frame carries only connection frames and a child's exit;
// an answer that arrives in a frame is not applied, so the dial's own
// result still is.
func answerInFrame(w *world) {
	w.request("start", "b")
	w.runAll(runEffectOf[rv.Dial](""))
	id := w.mustHold(runEffectOf[rv.Dial](""), "dial")
	if id == 0 {
		return
	}
	d := w.out[id].(loop.RunEffect).E.(rv.Dial)
	o := w.stepOut(loop.Frame{Ev: rv.Dialed{Try: d.Try, Conn: 77}})
	if len(o.Effects) > 0 || o.Accepted != 0 {
		w.fail("script: an answer in a frame changed the run")
	}
	res := w.carry(runEffectOf[rv.Dial](""))
	o = w.stepOut(res)
	w.expectAccepted(o, id, "the dial's result")
	if conn := resultOf(res).(rv.Dialed).Conn; conn != 0 && slices.ContainsFunc(o.Effects, func(e loop.Effect) bool {
		c, ok := e.(loop.CloseConn)
		return ok && c.Conn == conn
	}) {
		w.fail("script: the connection of the dial's result was closed")
	}
	w.runAll(nil)
}

// answerStagedAfterDrop: the server is dropped while its directory is
// being staged; the staged directory that returns is discarded, not
// published.
func answerStagedAfterDrop(w *world) {
	w.request("start", "b")
	w.runAll(stageOf(""))
	id := w.mustHold(stageOf(""), "staging")
	if id == 0 {
		return
	}
	run := w.out[id].(loop.Stage).Run
	w.raw("reload", "", func(wt loop.WaiterID) loop.Event {
		return w.reloadTo(wt, []loop.ServerDef{defs[0]}, loop.Rename{}, "")
	})
	o := w.stepOut(w.carry(stageOf("")))
	w.expectAccepted(o, id, "the staging")
	w.expectDiscard(o, run)
	w.runAll(nil)
	w.expectReleased(run)
}

// answerStagedAfterClose: the directory returns after Close began; it is
// discarded and Close still finishes.
func answerStagedAfterClose(w *world) {
	w.request("start", "b")
	w.runAll(stageOf(""))
	id := w.mustHold(stageOf(""), "staging")
	if id == 0 {
		return
	}
	run := w.out[id].(loop.Stage).Run
	w.request("close", "")
	o := w.stepOut(w.carry(stageOf("")))
	w.expectAccepted(o, id, "the staging")
	w.expectDiscard(o, run)
	w.runAll(nil)
	w.expectReleased(run)
	w.checkClosed()
}

// answerDialAfterClose: a connection a dial opens after Close began is
// closed, and Close still finishes.
func answerDialAfterClose(w *world) {
	w.request("start", "b")
	w.runAll(runEffectOf[rv.Dial](""))
	id := w.mustHold(runEffectOf[rv.Dial](""), "dial")
	if id == 0 {
		return
	}
	w.request("close", "")
	res := w.carry(runEffectOf[rv.Dial](""))
	o := w.stepOut(res)
	w.expectAccepted(o, id, "the dial's result")
	conn := resultOf(res).(rv.Dialed).Conn
	if conn == 0 {
		w.fail("script: the dial opened no connection")
		return
	}
	if !slices.ContainsFunc(o.Effects, func(e loop.Effect) bool {
		c, ok := e.(loop.CloseConn)
		return ok && c.Conn == conn
	}) {
		w.fail("script: a connection opened after Close stayed open")
	}
	w.runAll(nil)
	w.checkClosed()
}

// expectDiscard fails unless the step asked for the staged directory of run
// to be discarded.
func (w *world) expectDiscard(o loop.Out, run string) {
	if !slices.ContainsFunc(o.Effects, func(e loop.Effect) bool {
		d, ok := e.(loop.Discard)
		return ok && d.Run == run
	}) {
		w.fail("script: the staged directory of %s was not discarded", run)
	}
}

// expectReleased fails unless the daemon's lock of run is closed.
func (w *world) expectReleased(run string) {
	if d := w.dirs[run]; d != nil && d.daemonLock {
		w.fail("script: the daemon still holds the lock of %s", run)
	}
}
