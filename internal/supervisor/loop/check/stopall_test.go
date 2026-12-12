package check

import (
	"github.com/padmk/portside/internal/supervisor/loop"
)

// stopAllWithin is a stop-all's own deadline in the scripts: longer than
// a run's ladder with the shutdown's margin.
const stopAllWithin = 2*ladderWait + loop.ShutdownMargin

// stopAll asks for a stop-all whose caller armed its deadline within.
func (w *world) stopAll(within loop.Duration) loop.WaiterID {
	w.shutAsked, w.shutAll = true, true
	return w.raw("shutdown-all", "", func(id loop.WaiterID) loop.Event {
		return loop.Shutdown{Waiter: id, All: true, Within: within}
	})
}

// stopAllKeepsItsDeadline: a stop-all with its caller's deadline stays
// open past the run's expired stop and the shutdown's own margin, and is
// answered at that deadline with the run it could not end as its verdict.
func stopAllKeepsItsDeadline(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	d := w.runOf("a")
	shut := w.stopAll(stopAllWithin)
	w.runAll(writeSignals)
	w.fire(ladderWait) // the stop's deadline: nothing more is sent
	w.runAll(writeSignals)
	w.noReply(shut)
	if w.armed(ladderWait+loop.ShutdownMargin) != 0 {
		w.fail("script: the stop-all armed the shutdown's own margin instead of its caller's deadline")
		return
	}
	w.fire(stopAllWithin)
	w.expect(shut, loop.SaveFailed)
	if left := w.st.Left(); len(left) != 1 || string(left[0].ID) != d.id || left[0].Server != "a" {
		w.fail("script: the verdict at the deadline is %+v, want the run %s of a", left, d.id)
	}
	w.runAll(nil)
}

// stopAllEmptyWhenEveryRunEnds: a stop-all whose runs all end is answered
// before its deadline, and its verdict is empty.
func stopAllEmptyWhenEveryRunEnds(w *world) {
	w.request("start", "a")
	w.request("start", "b")
	w.runAll(nil)
	shut := w.stopAll(stopAllWithin)
	w.runAll(nil)
	w.expect(shut, loop.OK)
	if left := w.st.Left(); len(left) != 0 {
		w.fail("script: the verdict after every run ended is %+v, want none", left)
	}
}
