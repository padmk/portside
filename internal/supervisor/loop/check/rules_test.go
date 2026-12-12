package check

import (
	"strings"
	"testing"

	"github.com/padmk/portside/internal/shim/core"
	"github.com/padmk/portside/internal/supervisor/loop"
	rv "github.com/padmk/portside/internal/supervisor/runview"
)

// TestRules checks single rules of the stop ladder and the run ids on
// short scripts.
func TestRules(t *testing.T) {
	for _, c := range []struct {
		name string
		run  func(*world)
	}{
		{"run ids carry the epoch", ruleRunIDs},
		{"an ack of a superseded rung changes nothing", ruleStaleAck},
		{"a repeated Held does not extend the grace", ruleHeldNoGrace},
		{"a stop decides its first rung only on a proven session", ruleDeadlineThenStop},
		{"a staging failure's reason is the start's note and answer, and its end is stamped when it is seen", ruleStageFailure},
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

func writes(e loop.Effect) bool {
	_, ok := e.(loop.WriteSignal)
	return ok
}

// armed counts the outstanding timers of length after.
func (w *world) armed(after loop.Duration) int {
	n := 0
	for _, e := range w.out {
		if a, ok := e.(loop.Arm); ok && a.After == after {
			n++
		}
	}
	return n
}

func ruleRunIDs(w *world) {
	w.down()
	w.boot() // epoch 2
	w.request("start", "a")
	w.runAll(nil)
	if d := w.runOf("a"); d == nil || d.id != "e2-1" {
		w.fail("the first run of epoch 2 is %v, want e2-1", d)
	}
}

func ruleStaleAck(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	a := w.runOf("a")
	a.stubborn = 1
	w.request("stop", "a")
	w.runAll(writes)   // SIGINT decided and handed out
	w.fire(ladderWait) // the stop's deadline: no stop waits for the rung
	w.take(writes, 0)  // written before the deadline: the shim executes it
	w.runAll(nil)      // its ack comes back
	if a.lastKind != core.SigInt || !a.alive {
		w.fail("the child should have survived SIGINT")
	}
	if n := w.armed(loop.DefaultGrace); n != 0 {
		w.fail("the ack of a superseded rung armed %d grace timers", n)
	}
}

func ruleHeldNoGrace(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	a := w.runOf("a")
	a.stubborn = 1
	w.request("stop", "a")
	w.runAll(nil)
	if n := w.armed(loop.DefaultGrace); n != 1 {
		w.fail("a delivered SIGINT armed %d grace timers, want 1", n)
	}
	for range 3 {
		for _, id := range w.connIDs() {
			if c := w.conns[id]; c.run == a.id && c.open {
				c.frames = append(c.frames, rv.StatusFrame{On: rv.On{Lane: rv.Lane{Run: a.id}, Conn: id}, Status: status(a)})
			}
		}
		w.runAll(nil)
	}
	if n := w.armed(loop.DefaultGrace); n != 1 {
		w.fail("repeated Held reports left %d grace timers, want 1", n)
	}
}

func ruleDeadlineThenStop(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	a := w.runOf("a")
	w.dropConn(a.id)
	w.runAll(runEffectOf[rv.ProbeRun](""))
	stop := w.request("stop", "a") // no rung before the reproof
	w.fire(loop.DefaultGrace + loop.TermWait + loop.KillWait + loop.StopMargin)
	w.expect(stop, loop.NotStopped)
	w.runAll(nil) // the reproof finds the generation expired
	if a.lastSig != 0 || !a.alive {
		w.fail("the expired stop reached %s", a.id)
	}
	again := w.request("stop", "a")
	w.runAll(nil)
	w.expect(again, loop.OK)
	if a.alive || a.lastSig != 1 || a.lastKind != core.SigInt {
		w.fail("the later Stop should end %s with SIGINT numbered 1, got %d", a.id, a.lastSig)
	}
}

// ruleStageFailure: the executor's reason for a failed staging is the
// start's note and answer, and a busy port blocks the server.
func ruleStageFailure(w *world) {
	for _, busy := range []bool{true, false} {
		start := w.request("start", "a")
		w.runAll(stageOf(""))
		var stage loop.EffectID
		for _, id := range w.outOrder {
			if stageOf("")(w.out[id]) {
				stage = id
			}
		}
		e := w.remove(stage).(loop.Stage)
		text := "directory not found: /x"
		if busy {
			text = "port 1 is used by node (pid 7)"
		}
		failedAt := w.wallNow()
		w.step(loop.RunResult{ID: stage, Ev: rv.Staged{Lane: rv.Lane{Run: e.Run}}, Fail: &loop.StageFailure{Text: text, PortBusy: busy}})
		w.runAll(nil)
		kind, status := loop.Failed, loop.Crashed
		if busy {
			kind, status = loop.PortBusy, loop.Blocked
		}
		w.expectErr(start, kind, text)
		v := w.st.Views()[0]
		if v.Status != status || v.Note != text || v.Wanted {
			w.fail("after the failed staging a is %s %q wanted %v", v.Status, v.Note, v.Wanted)
		}
		if v.SettledAt != failedAt {
			w.fail("script: the failed staging ended a at %d, not at the host's time %d it was seen", v.SettledAt, failedAt)
		}
	}
}
