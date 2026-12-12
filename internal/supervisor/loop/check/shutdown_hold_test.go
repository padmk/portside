package check

import (
	"github.com/padmk/portside/internal/supervisor/loop"
)

// writeSignals holds the signal writes a stop sends, so the run never gets
// a signal and stays alive.
func writeSignals(e loop.Effect) bool {
	_, ok := e.(loop.WriteSignal)
	return ok
}

// shutdownHoldsExpiredRun: a stop-all stays open after the stop of a live
// run expired, until the run ends or the shutdown's deadline answers.
func shutdownHoldsExpiredRun(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	shut := w.request("shutdown-all", "")
	w.runAll(writeSignals)
	w.fire(ladderWait) // the stop's deadline: nothing more is sent
	w.runAll(writeSignals)
	w.noReply(shut)
	w.fire(ladderWait + loop.ShutdownMargin)
	w.expect(shut, loop.SaveFailed)
	w.runAll(nil)
}
