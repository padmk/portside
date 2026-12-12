package check

import (
	"strings"

	"github.com/padmk/portside/internal/supervisor/loop"
)

// The scripts of a start until ready (loop.ReadyWaiter): the run its
// request admitted alone answers it.

// behaveReadySuccessor: a run proven running that crashes before it was
// ready answers its start until ready with its exit, and the restart that
// follows by policy never serves that start.
func behaveReadySuccessor(w *world) {
	st := w.request("start-ready", "a")
	w.runAll(nil)
	w.noReply(st)
	first := w.runOf("a")
	if first == nil {
		w.fail("script: a was not launched")
		return
	}
	w.childEnds(first, 1, 60000)
	w.runAll(nil)
	w.expect(st, loop.Failed)
	if o := w.waiters[st].outcome; !strings.Contains(o.Err, "exited with code 1") || o.Run != first.id {
		w.fail("script: the start until ready failed with %+v, want the exit of run %s", o, first.id)
	}
	if !w.until(w.fresh("a", first)) {
		w.fail("script: the restart policy did not follow the crash")
		return
	}
	w.ready("a")
	w.expect(st, loop.Failed)
}

// behaveReadyStop: a Stop before the run is ready answers the start until
// ready as not ready.
func behaveReadyStop(w *world) {
	st := w.request("start-ready", "a")
	w.runAll(nil)
	w.noReply(st)
	w.request("stop", "a")
	w.runAll(nil)
	w.expectErr(st, loop.Withdrawn, loop.ErrStoppedNotReady)
}

// behaveReadyRestart: a Restart before the run is ready answers the start
// until ready bound to the old run as not ready; the Restart until ready
// is answered by its fresh run only.
func behaveReadyRestart(w *world) {
	st := w.request("start-ready", "a")
	w.runAll(nil)
	old := w.runOf("a")
	rs := w.request("restart-ready", "a")
	w.runAll(nil)
	w.expectErr(st, loop.Failed, loop.ErrReplacedNotReady)
	if !w.until(w.fresh("a", old)) {
		w.fail("script: the Restart started no fresh run")
		return
	}
	w.noReply(rs)
	w.ready("a")
	w.expect(rs, loop.OK)
}

// behaveReadyReuse: a start until ready of a run that is ready is answered
// at once, by that run.
func behaveReadyReuse(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	w.ready("a")
	before := w.runOf("a")
	st := w.request("start-ready", "a")
	w.expect(st, loop.OK)
	if w.runOf("a") != before || w.dirsOf("a") != 1 {
		w.fail("script: the start until ready started another run")
	}
}

// behaveReadyTask: a start until ready of a task is answered by the exit
// of the run it started, not by an earlier success.
func behaveReadyTask(w *world) {
	first := w.request("start-ready", "t")
	w.runAll(nil)
	w.noReply(first)
	one := w.runOf("t")
	if one == nil {
		w.fail("script: the task was not launched")
		return
	}
	w.childEnds(one, 0, 1000)
	w.runAll(nil)
	w.expect(first, loop.OK)
	again := w.request("start-ready", "t")
	w.runAll(nil)
	w.noReply(again)
	two := w.runOf("t")
	if two == nil || two == one {
		w.fail("script: the second start did not run the task again")
		return
	}
	w.childEnds(two, 3, 1000)
	w.runAll(nil)
	w.expect(again, loop.Failed)
	if o := w.waiters[again].outcome; !strings.Contains(o.Err, "exited with code 3") || o.Run != two.id {
		w.fail("script: the task's second start failed with %+v, want the exit of run %s", o, two.id)
	}
}
