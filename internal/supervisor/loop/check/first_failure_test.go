package check

import (
	"strings"

	"github.com/padmk/portside/internal/shim/core"
	"github.com/padmk/portside/internal/supervisor/loop"
	rv "github.com/padmk/portside/internal/supervisor/runview"
)

// behaveFirstFailure: a run that ends before its running was proven fails
// its start at once with its exit, and the restart policy goes on.
func behaveFirstFailure(w *world) {
	start := w.request("start", "a")
	w.runAll(runEffectOf[rv.Dial](""))
	d := w.runOf("a")
	if d == nil {
		w.fail("script: a was not launched")
		return
	}
	w.childEnds(d, 3, 1000)
	w.runAll(nil)
	w.expect(start, loop.Failed)
	if err := w.waiters[start].outcome.Err; !strings.Contains(err, "exited with code 3") {
		w.fail("script: the start failed with %q, want the exit code", err)
	}
	if got := w.waiters[start].outcome.Run; got != loop.RunID(d.id) {
		w.fail("script: the start failed naming run %q, want the run it spawned %q", got, d.id)
	}
	w.fire(loop.RestartDelay)
	w.runAll(nil)
	if again := w.runOf("a"); again == nil || again == d {
		w.fail("script: the restart did not follow the failed start")
	}
}

// behaveFirstFailureRestart: a Restart whose fresh run ends before its
// running was proven fails with that run's exit, naming that run and not
// the one it replaced.
func behaveFirstFailureRestart(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	old := w.runOf("a")
	if old == nil {
		w.fail("script: a was not running")
		return
	}
	rs := w.request("restart", "a")
	w.runAll(runEffectOf[rv.Dial](""))
	fresh := w.runOf("a")
	if fresh == nil || fresh == old {
		w.fail("script: the Restart launched no fresh run")
		return
	}
	w.childEnds(fresh, 3, 1000)
	w.runAll(nil)
	w.expect(rs, loop.Failed)
	if got := w.waiters[rs].outcome.Run; got != loop.RunID(fresh.id) {
		w.fail("script: the Restart failed naming run %q, want its fresh run %q", got, fresh.id)
	}
}

// behaveProvenStart: a start answered once its run ran is not answered
// again when that run crashes later.
func behaveProvenStart(w *world) {
	start := w.request("start", "a")
	w.runAll(nil)
	w.expect(start, loop.OK)
	d := w.runOf("a")
	if d == nil {
		w.fail("script: a was not running")
		return
	}
	w.childEnds(d, 1, 60000)
	w.runAll(nil)
	w.expect(start, loop.OK)
}

// behaveTaskSuccess: a task that exits 0 before anything else is a success.
func behaveTaskSuccess(w *world) {
	start := w.request("start", "t")
	w.runAll(nil)
	w.expect(start, loop.OK)
}

// The helper held its lock at the probe but exited before the dial.
// Only the next probe can tell how the task ended.
func behaveTaskDisconnect(w *world) {
	start := w.request("start", "t")
	w.runAll(runEffectOf[rv.Dial](""))
	d := w.runOf("t")
	if d == nil {
		w.fail("script: task was not launched")
		return
	}
	// The first hello already reports the exit. The helper is draining
	// output and still holds the lock when the connection closes.
	dial := runEffectOf[rv.Dial](d.id)
	w.take(dial, 0)
	c := w.conns[w.nextConn]
	hello := c.frames[0].(rv.StatusFrame)
	hello.Status.Phase, hello.Status.HasExit = core.Exited, true
	c.frames[0] = hello
	w.dropConn(d.id)
	w.runAll(dial)
	w.childEnds(d, 0, 1)
	w.runAll(nil)
	w.fire(loop.ProbeBackoff)
	w.runAll(nil)
	w.expect(start, loop.OK)
}
