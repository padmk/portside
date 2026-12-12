package check

import (
	"slices"
	"strings"
	"testing"

	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/supervisor/loop"
	rv "github.com/padmk/portside/internal/supervisor/runview"
)

// TestBehaviour holds one script per rule the loop took over from the
// old core, among them the old core's scenarios of request ordering,
// dependency progress, reload blockers and copy dismissal. Each fails
// when its rule is removed (TestMutants).
func TestBehaviour(t *testing.T) {
	for _, c := range []struct {
		name string
		defs []loop.ServerDef
		run  func(*world)
	}{
		{"shutdown: a stop-all stays open past an expired stop", []loop.ServerDef{srv("a", 1)}, shutdownHoldsExpiredRun},
		{"stop-all: its caller's deadline answers it, with the run it could not end", []loop.ServerDef{srv("a", 1)}, stopAllKeepsItsDeadline},
		{"stop-all: the verdict is empty once every run ended", []loop.ServerDef{srv("a", 1), srv("b", 2)}, stopAllEmptyWhenEveryRunEnds},
		{"restart: always restarts a clean exit", []loop.ServerDef{always("x", 1)}, behaveAlways},
		{"restart: a restart waits for every target's run", []loop.ServerDef{srv("web", 1), srv("api", 2)}, behaveBarrier},
		{"restart: a watch restart leaves a disabled server alone", []loop.ServerDef{srv("a", 1), disabled("c", 2)}, behaveWatch},
		{"restart: a memory stop ends the intent and fires on_crash", []loop.ServerDef{onFailure("a", 1)}, behaveMemory},
		{"readiness: a start until ready waits for the check", []loop.ServerDef{srv("b", 1)}, behaveUntilReady},
		{"readiness: a loss while the session is re-proven counts", []loop.ServerDef{srv("b", 1)}, behaveLossUnheld},
		{"readiness: a start until ready after a daemon restart waits for this daemon's check", []loop.ServerDef{srv("b", 1)}, behaveReadyAfterRestart},
		{"readiness: a successor run never serves a start until ready", []loop.ServerDef{onFailure("a", 1)}, behaveReadySuccessor},
		{"readiness: a Stop before readiness answers a start until ready as not ready", []loop.ServerDef{srv("a", 1)}, behaveReadyStop},
		{"readiness: a Restart before readiness answers the old run's waiter, and its fresh run its own", []loop.ServerDef{srv("a", 1)}, behaveReadyRestart},
		{"readiness: a start until ready of a ready run is answered at once", []loop.ServerDef{srv("a", 1)}, behaveReadyReuse},
		{"readiness: a start until ready of a task is answered by its own run's exit", []loop.ServerDef{task("t")}, behaveReadyTask},
		{"dependencies: a lost prerequisite fails a start", []loop.ServerDef{srv("a", 1), srv("b", 2, "a"), srv("c", 3, "b")}, behaveLoss},
		{"dependencies: a prerequisite whose child exited admits no dependent", []loop.ServerDef{srv("db", 1), srv("app", 2, "db")}, behaveExitedPrereq},
		{"dependencies: a start waits anew for its next prerequisite", []loop.ServerDef{srv("app", 1, "first", "second"), srv("first", 2), srv("second", 3)}, behaveWaitAnew},
		{"dependencies: a reload that ends the wait ends its deadline", []loop.ServerDef{srv("db", 1), srv("app", 2, "db")}, behaveWaitEnds},
		{"dependencies: a prerequisite's failure keeps its message", []loop.ServerDef{srv("db", 1), srv("app", 2, "db")}, behaveDepFailure},
		{"dependencies: a later Stop of a prerequisite fails an earlier start", []loop.ServerDef{srv("app", 1, "first", "second"), srv("first", 2), srv("second", 3)}, behaveStopWins},
		{"dependencies: a second Start is not failed by a Stop asked before it", []loop.ServerDef{srv("app", 1, "first", "second"), srv("first", 2), srv("second", 3)}, behaveSecondStart},
		{"dependencies: a restored prerequisite restarts after release", []loop.ServerDef{srv("db", 1), srv("app", 2, "db")}, behaveAfterRelease},
		{"dependencies: an automatic restart a Start waits on is the Start's own", []loop.ServerDef{srv("db", 1), onFailure("app", 2)}, behaveRetryKeepsExplicit},
		{"reload: a rename does not start a server whose Stop ended first", []loop.ServerDef{srv("web", 1)}, behaveRenameAfterOwnStop},
		{"dependencies: a bulk start shares its task", []loop.ServerDef{task("t"), srv("gate", 2), srv("app", 1, "gate", "t")}, behaveBulkStart},
		{"dependencies: a task that failed before the start runs again", []loop.ServerDef{task("t"), srv("app", 1, "t")}, behaveTaskSince},
		{"dependencies: a task's start that failed after its success fails the dependent", []loop.ServerDef{task("t"), srv("app", 1, "t")}, behaveTaskFailedAfter},
		{"dependencies: an automatic restart needs only its direct tasks", []loop.ServerDef{task("migrate"), srv("db", 1), onFailureOn("app", 2, "db")}, behaveAutoDirect},
		{"dependencies: a task's success counts for an automatic restart after a daemon restart", []loop.ServerDef{task("migrate"), onFailureOn("app", 1, "migrate")}, behaveTaskKept},
		{"dependencies: a fired backoff stays an automatic restart after a daemon restart", []loop.ServerDef{task("migrate"), onFailureOn("app", 1, "migrate")}, behaveBackoffKept},
		{"start: a run that ends before running is proven fails the start with its exit", []loop.ServerDef{onFailure("a", 1)}, behaveFirstFailure},
		{"restart: a fresh run that ends before running is proven fails the Restart with that run's exit", []loop.ServerDef{onFailure("a", 1)}, behaveFirstFailureRestart},
		{"start: a run proven running succeeds and is not answered again", []loop.ServerDef{onFailure("a", 1)}, behaveProvenStart},
		{"start: a task that exits 0 stays a success", []loop.ServerDef{task("t")}, behaveTaskSuccess},
		{"start: a task exits between the lock probe and the dial", []loop.ServerDef{task("t")}, behaveTaskDisconnect},
		{"dependencies: a start fails after waiting for readiness too long", []loop.ServerDef{srv("db", 1), srv("app", 2, "db")}, behaveDeadline},
		{"dependencies: a port another server holds fails the start", []loop.ServerDef{srv("a", 1), srv("c", 1)}, behavePortBusy},
		{"reload: a start of a removed server ends Removed", []loop.ServerDef{srv("app", 1, "db"), srv("db", 2)}, behaveRemoved},
		{"reload: a new record waits for its dropped namesake's run", []loop.ServerDef{srv("x", 1)}, behaveNamesake},
		{"reload: a rename starts a disabled server", []loop.ServerDef{srv("web", 1)}, behaveRename},
		{"reload: a rename waits for the old name's run, also over two reloads", []loop.ServerDef{srv("web", 1)}, behaveRenameWaits},
		{"reload: a clean exit keeps its launch kind", []loop.ServerDef{srv("a", 0)}, behaveExitKind},
		{"reload: an ordinary run keeps readiness", []loop.ServerDef{srv("a", 0)}, func(w *world) { behaveReloadReadiness(w, false) }},
		{"reload: a task run cannot become ready", []loop.ServerDef{task("a")}, func(w *world) { behaveReloadReadiness(w, true) }},
		{"reload: a task success survives recovery", []loop.ServerDef{task("a")}, behaveReloadTaskSuccess},
		{"restore: a worker cannot complete a new task", []loop.ServerDef{srv("a", 0)}, behaveKindChange},
		{"restore: a task cannot serve a new worker", []loop.ServerDef{task("a")}, behaveKindChange},
		{"reload: dependency timeout describes the live run", []loop.ServerDef{task("a"), srv("app", 1, "a")}, behaveReloadDeadline},
		{"reload: automatic restart still needs a live ordinary prerequisite", []loop.ServerDef{srv("a", 0), srv("db", 1), onFailureOn("app", 2, "db")}, behaveReloadAuto},
		{"reload: automatic restart waits for an ordinary replacement", []loop.ServerDef{task("a"), srv("db", 1), onFailureOn("app", 2, "db")}, behaveReloadReplacement},
		{"reload: a changed launch restarts the run, an unchanged one keeps it", []loop.ServerDef{srv("a", 1)}, behaveStale},
		{"copies: a dismissed copy stops and goes", defs, behaveDismiss},
		{"copies: a dismiss waits for the removal of an idle copy", defs, behaveDismissIdle},
		{"copies: a dismiss of a new copy answers by the old copy's deadline", defs, behaveDismissAgain},
		{"copies: a dismiss that did not stop the copy can be asked again", defs, behaveDismissRetry},
		{"copies: a copy is not brought back after a reboot", defs, behaveCopyReboot},
		{"restore: a reboot brings back enabled servers only", []loop.ServerDef{srv("a", 1), disabled("c", 2)}, behaveRestoreEnabled},
		{"times: a run that a reboot ended is stamped with the time the loop saw it", []loop.ServerDef{srv("a", 1)}, behaveRebootStamp},
		{"times: a Stop that ends a server with no run is stamped with the time it was asked", []loop.ServerDef{srv("a", 1)}, behaveStopStamp},
		{"config: a read that fails publishes its error with its revision", nil, behaveConfigRead},
		{"restore: a start asked while a rebooted run is found stands", []loop.ServerDef{disabled("c", 1)}, behaveStartOverReboot},
		{"restore: a crash of a run the daemon attached restarts by its policy", []loop.ServerDef{disabledOnFailure("c", 1)}, behaveAttachedRestart},
		{"other: a run's definition is read out as a copy", []loop.ServerDef{srv("db", 1), srv("app", 2, "db")}, behaveDefCopy},
		{"other: a schedule skips a server that is stopping", []loop.ServerDef{srv("a", 1)}, behaveSchedule},
		{"stop: a Stop during restart backoff waits for the save of its intent", []loop.ServerDef{always("a", 1)}, behaveStopBackoffSaveHeld},
		{"other: an ended namesake cannot hide a live run at Close", []loop.ServerDef{srv("x", 1)}, behaveCloseLiveNamesake},
		{"other: an ended namesake cannot hide a live run at a Stop deadline", []loop.ServerDef{srv("x", 1)}, behaveDeadlineLiveNamesake},
		{"other: Close answers a Stop from every run of its name", []loop.ServerDef{srv("x", 1)}, behaveCloseNamesake},
		{"other: a Stop of a run that changed is refused", []loop.ServerDef{srv("a", 1)}, behaveRunChanged},
		{"terminal: a terminal of a replaced run reaches no connection", []loop.ServerDef{srv("a", 1)}, behaveTerminalReplaced},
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

func srv(name string, port int, deps ...string) loop.ServerDef {
	return loop.ServerDef{Name: name, Port: port, DependsOn: deps, Enabled: true}
}

func always(name string, port int) loop.ServerDef {
	d := srv(name, port)
	d.Restart = loop.RestartAlways
	return d
}

func onFailure(name string, port int) loop.ServerDef { return onFailureOn(name, port) }

func onFailureOn(name string, port int, deps ...string) loop.ServerDef {
	d := srv(name, port, deps...)
	d.Restart = loop.RestartOnFailure
	return d
}

func disabled(name string, port int) loop.ServerDef {
	d := srv(name, port)
	d.Enabled = false
	return d
}

func disabledOnFailure(name string, port int) loop.ServerDef {
	d := onFailure(name, port)
	d.Enabled = false
	return d
}

func task(name string) loop.ServerDef { return loop.ServerDef{Name: name, Task: true, Enabled: true} }

// script runs a script; a panic (a planted defect may leave a script's
// world without the run it expects) fails it like a check.
func (w *world) script(run func(*world)) {
	defer func() {
		if p := recover(); p != nil {
			w.fail("script: panic: %v", p)
		}
	}()
	run(w)
}

// until runs everything and fires timers, earliest first, until cond
// holds; false when no timer is left first.
func (w *world) until(cond func() bool) bool {
	for range 400 {
		w.runAll(nil)
		if w.bad != "" || cond() {
			return w.bad == ""
		}
		var timer loop.EffectID
		for _, id := range w.outOrder {
			if _, ok := w.out[id].(loop.Arm); ok && (timer == 0 || w.due[id] < w.due[timer]) {
				timer = id
			}
		}
		if timer == 0 {
			return false
		}
		w.now = max(w.now, w.due[timer])
		w.answer(timer, 0)
	}
	return false
}

// raw sends an event with a new waiter, leaving the user's last
// requests alone.
func (w *world) raw(kind, server string, mk func(loop.WaiterID) loop.Event) loop.WaiterID {
	w.nextWaiter++
	id := w.nextWaiter
	w.waiters[id] = &waiter{epoch: w.epoch, kind: kind, server: server, asked: w.now}
	w.log("send %s %s (w%d)", kind, server, id)
	w.step(mk(id))
	w.waiters[id].admitted = true
	return id
}

func (w *world) ready(server string) {
	if d := w.runOf(server); d != nil {
		w.check(d, true)
		w.runAll(nil)
	}
}

func (w *world) view(name string) loop.View {
	for _, v := range w.st.Views() {
		if v.Name == name && !v.Dropped {
			return v
		}
	}
	return loop.View{}
}

func (w *world) dirsOf(server string) int {
	n := 0
	for _, d := range w.dirs {
		if d.server == server {
			n++
		}
	}
	return n
}

// fresh says server has a running run other than old.
func (w *world) fresh(server string, old *dir) func() bool {
	return func() bool { d := w.runOf(server); return d != nil && d != old && d.alive }
}

func (w *world) expectErr(wt loop.WaiterID, kind loop.OutcomeKind, err string) {
	w.expect(wt, kind)
	if got := w.waiters[wt].outcome.Err; got != err {
		w.fail("script: waiter %d's error is %q, want %q", wt, got, err)
	}
}

func behaveAlways(w *world) {
	w.request("start", "x")
	w.runAll(nil)
	first := w.runOf("x")
	w.childEnds(first, 0, 1000)
	if !w.until(w.fresh("x", first)) {
		w.fail("script: x did not restart after a clean exit")
	}
}

// behaveBarrier is the old core's bulk restart: web's run is gone, but
// web starts only once api's run is gone too.
func behaveBarrier(w *world) {
	w.request("start", "web")
	w.request("start", "api")
	w.runAll(nil)
	web, api := w.runOf("web"), w.runOf("api")
	api.stubborn = 2
	st := w.request("restart", "web+api")
	w.runAll(nil)
	if web.alive || !api.alive || w.dirsOf("web") != 1 {
		w.fail("script: web started again while api's run still runs")
	}
	if !w.until(func() bool { return w.fresh("web", web)() && w.fresh("api", api)() }) {
		w.fail("script: the restart did not bring both back")
	}
	w.expect(st, loop.OK)
}

func behaveWatch(w *world) {
	w.request("start", "a")
	w.request("start", "c")
	w.runAll(nil)
	a, c := w.runOf("a"), w.runOf("c")
	a.exempt = true
	w.step(loop.WatchRestart{Name: "a", Record: w.recordOf("a"), Run: a.id})
	w.step(loop.WatchRestart{Name: "c", Record: w.recordOf("c"), Run: c.id})
	if !w.until(w.fresh("a", a)) {
		w.fail("script: the watch restart did not restart a")
	}
	if !c.alive || len(c.sigs) != 0 {
		w.fail("script: the watch restart reached the disabled c")
	}
}

func behaveMemory(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	a := w.runOf("a")
	a.exempt, a.memory = true, true
	w.step(loop.OverMemory{Name: "a", Record: w.recordOf("a"), Run: a.id, Note: "over its memory limit"})
	w.until(func() bool { return false })
	if a.alive || w.hooks[a.id] != 1 || w.dirsOf("a") != 1 || w.diskWants("a") {
		w.fail("script: after the memory stop a runs %v, on_crash fired %d times, %d runs, wanted %v",
			a.alive, w.hooks[a.id], w.dirsOf("a"), w.diskWants("a"))
	}
	if v := w.view("a"); v.Status != loop.Stopped || v.Note != "over its memory limit" {
		w.fail("script: a after the memory stop: %+v", v)
	}
}

// behaveReadyAfterRestart: a run ready under the previous daemon serves
// a start until ready only once a check of this daemon found it ready.
func behaveReadyAfterRestart(w *world) {
	w.request("start", "b")
	w.runAll(nil)
	w.ready("b")
	w.down()
	w.boot()
	w.runAll(nil)
	st := w.request("start-ready", "b")
	w.runAll(nil)
	if w.waiters[st].replies != 0 {
		w.fail("script: the start until ready was answered before a check of this daemon")
	}
	w.ready("b")
	w.expect(st, loop.OK)
}

func behaveUntilReady(w *world) {
	st := w.request("start-ready", "b")
	w.runAll(nil)
	w.noReply(st)
	w.ready("b")
	w.expect(st, loop.OK)
	if d := w.runOf("b"); d.recovers != 1 {
		w.fail("script: on_recover fired %d times", d.recovers)
	}
}

// behaveLossUnheld: a failed check that comes while the run's session
// is re-proven is a loss, so the run is not ready once held again.
func behaveLossUnheld(w *world) {
	w.request("start", "b")
	w.runAll(nil)
	w.ready("b")
	b := w.runOf("b")
	w.dropConn(b.id)
	w.runAll(runEffectOf[rv.ProbeRun](""))
	w.check(b, false)
	w.runAll(nil)
	st := w.request("start-ready", "b")
	w.runAll(nil)
	w.noReply(st)
	w.ready("b")
	w.expect(st, loop.OK)
}

// behaveLoss is the old core's probe loss: a prerequisite that stopped
// answering fails a start that needs it.
func behaveLoss(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	w.ready("a")
	w.request("start", "b")
	w.runAll(nil)
	w.ready("b")
	w.check(w.runOf("a"), false)
	st := w.request("start", "c")
	w.runAll(nil)
	w.expectErr(st, loop.Failed, "dependency a did not become ready: a: port closed")
}

func behaveExitedPrereq(w *world) {
	w.request("start", "db")
	w.runAll(nil)
	w.ready("db")
	d := w.runOf("db")
	w.childEnds(d, 1, 1000)
	// Only the child's last status arrives; its EOF is still on the way.
	for _, id := range w.connIDs() {
		if c := w.conns[id]; c.run == d.id && c.open && len(c.frames) > 0 {
			w.deliver(id)
		}
	}
	st := w.request("start-ready", "app")
	w.runAll(nil)
	if w.dirsOf("app") != 0 {
		w.fail("script: app started after db's child exited")
	}
	w.expect(st, loop.Failed)
}

// at moves the clock to t and fires the timers due by then.
func (w *world) at(t loop.Duration) {
	w.now = t
	w.log("time is %ds", w.now/loop.Second)
	for id := w.dueTimer(); id != 0 && w.bad == ""; id = w.dueTimer() {
		w.answer(id, 0)
	}
}

func behaveWaitAnew(w *world) {
	st := w.request("start-ready", "app")
	w.runAll(nil)
	w.at(loop.DependencyWait - loop.Second)
	w.ready("first")
	w.runAll(nil)
	w.at(loop.DependencyWait)
	w.ready("second")
	w.runAll(nil)
	w.ready("app")
	w.expect(st, loop.OK)
}

func behaveWaitEnds(w *world) {
	saves := func(e loop.Effect) bool { _, ok := e.(loop.Save); return ok }
	st := w.request("start-ready", "app")
	w.runAll(saves)
	w.raw("reload", "", func(id loop.WaiterID) loop.Event {
		return w.reloadTo(id, []loop.ServerDef{srv("db", 1), srv("app", 2)}, loop.Rename{}, "")
	})
	w.runAll(saves)
	w.at(loop.DependencyWait)
	w.runAll(nil)
	w.ready("app")
	w.expect(st, loop.OK)
}

func behaveDepFailure(w *world) {
	st := w.request("start-ready", "app")
	w.runAll(stageOf(""))
	w.take(stageOf(""), 1)
	w.runAll(nil)
	want := "dependency db failed: could not stage the run directory"
	w.expectErr(st, loop.Failed, want)
	if v := w.view("app"); v.Status != loop.Crashed || v.Note != want || w.waiters[st].outcome.Dependency != "db" {
		w.fail("script: app after its prerequisite failed: %+v", v)
	}
}

// behaveStopWins: a Stop of a prerequisite after the start was asked is
// final for that start.
func behaveStopWins(w *world) {
	st := w.request("start-ready", "app")
	w.runAll(nil)
	stop := w.request("stop", "second")
	w.runAll(nil)
	w.expect(stop, loop.OK)
	w.ready("first")
	w.expectErr(st, loop.Failed, "dependency second did not become ready: second: stopped")
	if w.dirsOf("second") != 0 {
		w.fail("script: second was started after its Stop")
	}
}

// behaveSecondStart: a second start of a dependent is not failed by a
// Stop of its prerequisite asked before it.
func behaveSecondStart(w *world) {
	first := w.request("start-ready", "app")
	w.runAll(nil)
	stop := w.request("stop", "second")
	w.runAll(nil)
	w.expect(stop, loop.OK)
	again := w.request("start-ready", "app")
	w.runAll(nil)
	w.ready("first")
	w.ready("second")
	w.ready("app")
	w.expect(first, loop.OK)
	w.expect(again, loop.OK)
}

// The daemon dies after signalling db but before saving the Stop. A
// dependent started on the next daemon waits for the restored db to
// resume after the old run settles.
func behaveAfterRelease(w *world) {
	w.request("start", "db")
	w.runAll(nil)
	w.request("stop", "db")
	w.runAll(saves)
	w.down()
	w.boot()
	st := w.request("start-ready", "app")
	w.runAll(runEffectOf[rv.CreateSettled](""))
	w.noReply(st)
	w.runAll(nil)
	w.ready("db")
	w.ready("app")
	w.expect(st, loop.OK)
}

// behaveRetryKeepsExplicit: the user stops db, then starts app, which
// does not depend on db; a failed save keeps the Start unanswered while
// app runs, a reload makes app depend on db, and app crashes: its
// automatic restart, which the Start waits on, is the user's explicit
// start, so it starts db again and the Start is answered OK.
func behaveRetryKeepsExplicit(w *world) {
	w.request("start", "db")
	w.runAll(nil)
	w.ready("db")
	stop := w.request("stop", "db")
	w.until(func() bool { return w.waiters[stop].replies > 0 })
	w.expect(stop, loop.OK)
	st := w.request("start", "app")
	w.runAll(saves)
	w.take(saves, saveOK)
	w.take(saves, saveFailBefore)
	w.runAll(saves)
	w.noReply(st)
	w.raw("reload", "", func(id loop.WaiterID) loop.Event {
		return w.reloadTo(id, []loop.ServerDef{srv("db", 1), onFailureOn("app", 2, "db")}, loop.Rename{}, "")
	})
	w.childEnds(w.runOf("app"), 1, 1000)
	w.until(func() bool { return w.dirsOf("db") == 2 })
	w.ready("db")
	w.ready("app")
	w.expect(st, loop.OK)
}

// behaveRenameAfterOwnStop: a Stop of the old name that ended before the
// rename applies ends its intent, so the rename does not start the new
// name.
func behaveRenameAfterOwnStop(w *world) {
	w.request("start", "web")
	w.runAll(nil)
	rename := w.rename("web", "site")
	stop := w.request("stop", "web")
	w.until(func() bool { return w.waiters[stop].replies > 0 })
	w.expect(stop, loop.OK)
	rl := w.raw("reload", "", func(id loop.WaiterID) loop.Event {
		return w.reloadTo(id, []loop.ServerDef{srv("site", 1)}, rename, "")
	})
	w.expectErr(rl, loop.OK, "")
	w.runAll(nil)
	if w.dirsOf("site") != 0 || w.view("site").Wanted {
		w.fail("script: the rename started site after web's Stop")
	}
}

func behaveBulkStart(w *world) {
	// Success from a separate request must not satisfy the bulk start.
	w.request("start", "t")
	w.runAll(nil)
	previous := w.runOf("t")
	w.childEnds(previous, 0, 1000)
	w.runAll(nil)
	before := w.dirsOf("t")

	app := w.request("start-together", "app+t")
	// app waits for gate: its start is accepted in the step that admitted it.
	w.expect(app, loop.Accepted)
	w.runAll(nil)
	task := w.runOf("t")
	if task == nil || task == previous || w.dirsOf("app") != 0 || w.view("app").WaitsFor != "gate" {
		w.fail("script: the task must run while the dependent waits for gate")
		return
	}
	w.childEnds(task, 0, 1000)
	w.runAll(nil)
	if !w.taskDone("t") || w.dirsOf("app") != 0 {
		w.fail("script: the task must finish before the dependent starts")
		return
	}

	// Only now can the dependent check the task's success and start.
	w.ready("gate")
	if got := w.dirsOf("t") - before; got != 1 {
		w.fail("script: one bulk request ran its task %d times", got)
	}
	if w.dirsOf("app") != 1 {
		w.fail("script: the dependent did not start once its prerequisites were ready")
	}
}

// behaveTaskSince: a task whose last run failed before the start runs
// again for it.
func behaveTaskSince(w *world) {
	w.request("start", "t")
	w.runAll(nil)
	first := w.runOf("t")
	w.childEnds(first, 1, 1000)
	w.runAll(nil)
	st := w.request("start-ready", "app")
	w.runAll(nil)
	again := w.runOf("t")
	if again == nil || again == first {
		w.fail("script: the task did not run again")
		return
	}
	w.childEnds(again, 0, 1000)
	w.runAll(nil)
	w.ready("app")
	w.expect(st, loop.OK)
}

// behaveTaskFailedAfter: the task's run exits 0 after a Restart asked
// for both, then its own new start fails; the dependent's start fails
// instead of counting the earlier success.
func behaveTaskFailedAfter(w *world) {
	w.request("start", "t")
	w.runAll(nil)
	t1 := w.runOf("t")
	w.childEnds(t1, 0, 1000) // the loop learns it only after the Restart
	st := w.request("restart-ready", "app+t")
	w.runAll(stageOf(""))
	w.take(stageOf(""), 1) // the task's new run cannot be staged
	w.runAll(nil)
	w.expect(st, loop.Failed)
	if w.dirsOf("app") != 0 {
		w.fail("script: app was started after its task's start failed")
	}
}

func behaveAutoDirect(w *world) {
	w.request("start", "db")
	w.runAll(nil)
	w.ready("db")
	w.request("start", "app")
	w.runAll(nil)
	app := w.runOf("app")
	next := []loop.ServerDef{task("migrate"), srv("db", 1, "migrate"), onFailureOn("app", 2, "db")}
	w.raw("reload", "", func(id loop.WaiterID) loop.Event { return w.reloadTo(id, next, loop.Rename{}, "") })
	w.childEnds(app, 1, 1000)
	if !w.until(w.fresh("app", app)) {
		w.fail("script: the automatic restart waited for a task that is not its own prerequisite")
	}
}

// crashedAfterTask runs migrate to success, then app, which crashes.
func (w *world) crashedAfterTask() *dir {
	w.request("start", "app")
	w.runAll(nil)
	w.childEnds(w.runOf("migrate"), 0, 1000)
	w.runAll(nil)
	w.ready("app")
	app := w.runOf("app")
	w.childEnds(app, 1, 1000)
	return app
}

func behaveTaskKept(w *world) {
	app := w.crashedAfterTask()
	w.runAll(nil)
	w.crash()
	if !w.until(w.fresh("app", app)) {
		w.fail("script: the automatic restart did not follow the daemon's restart")
	}
}

func behaveBackoffKept(w *world) {
	app := w.crashedAfterTask()
	// The old run is not released yet when the backoff fires.
	settles := func(e loop.Effect) bool {
		x, ok := e.(loop.RunEffect)
		if !ok {
			return false
		}
		_, ok = x.E.(rv.CreateSettled)
		return ok
	}
	w.runAll(settles)
	w.at(w.now + loop.RestartDelay)
	w.runAll(settles)
	w.crash()
	if !w.until(w.fresh("app", app)) {
		w.fail("script: the automatic restart did not follow the daemon's restart")
	}
	if w.dirsOf("migrate") != 1 {
		w.fail("script: the automatic restart ran migrate again")
	}
}

func behaveDeadline(w *world) {
	st := w.request("start-ready", "app")
	w.until(func() bool { return w.waiters[st].replies > 0 })
	w.expectErr(st, loop.Failed, "dependency db did not become ready: db: not ready after 3m0s: waiting for readiness")
}

func behavePortBusy(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	st := w.request("start", "c")
	w.runAll(nil)
	w.expectErr(st, loop.PortBusy, "port 1 is in use by a")
	if v := w.view("c"); v.Status != loop.Blocked {
		w.fail("script: c after a port conflict: %+v", v)
	}
	w.step(loop.PortFree{Name: "c"})
	if v := w.view("c"); v.Status != loop.Stopped {
		w.fail("script: c after its port was freed: %+v", v)
	}
}

func behaveRemoved(w *world) {
	st := w.request("start-ready", "app")
	w.runAll(nil)
	w.raw("reload", "", func(id loop.WaiterID) loop.Event {
		return w.reloadTo(id, []loop.ServerDef{srv("db", 2)}, loop.Rename{}, "")
	})
	w.expectErr(st, loop.Removed, loop.ErrRemovedNotReady)
}

func behaveNamesake(w *world) {
	w.request("start", "x")
	w.runAll(nil)
	old := w.runOf("x")
	old.stubborn = 2
	w.raw("reload", "", func(id loop.WaiterID) loop.Event { return w.reloadTo(id, nil, loop.Rename{}, "") })
	w.runAll(nil)
	// On another port, so only the name holds it back.
	w.raw("reload", "", func(id loop.WaiterID) loop.Event {
		return w.reloadTo(id, []loop.ServerDef{srv("x", 5)}, loop.Rename{}, "")
	})
	// The new record waits for the old run: a Start is answered busy.
	w.expectErr(w.request("start", "x"), loop.Busy, loop.ErrBusy)
	w.runAll(nil)
	if w.dirsOf("x") != 1 {
		w.fail("script: x started again while its dropped namesake's run runs")
	}
	w.until(func() bool { return !old.alive })
	w.runAll(nil)
	st := w.request("start", "x")
	if !w.until(w.fresh("x", old)) {
		w.fail("script: x did not start once the old run was gone")
	}
	w.expect(st, loop.OK)
}

func behaveRename(w *world) {
	w.request("start", "web")
	w.runAll(nil)
	site := disabled("site", 2)
	w.raw("reload", "", func(id loop.WaiterID) loop.Event {
		return w.reloadTo(id, []loop.ServerDef{site}, w.rename("web", "site"), "")
	})
	w.runAll(nil)
	if d := w.runOf("site"); d == nil || !d.alive {
		w.fail("script: the rename did not start site")
	}
}

func behaveRenameWaits(w *world) {
	for _, twoSaves := range []bool{false, true} {
		w.request("start", "web")
		w.runAll(nil)
		old := w.runOf("web")
		old.stubborn = 2
		if twoSaves {
			w.raw("reload", "", func(id loop.WaiterID) loop.Event { return w.reloadTo(id, nil, loop.Rename{}, "") })
			w.runAll(nil)
		}
		site := srv("site", 2)
		rename := w.rename("web", "site")
		w.raw("reload", "", func(id loop.WaiterID) loop.Event { return w.reloadTo(id, []loop.ServerDef{site}, rename, "") })
		if twoSaves {
			// The first save dropped web: a Start of site is answered busy
			// while web's run runs, and the user starts site once it ended.
			w.expectErr(w.request("start", "site"), loop.Busy, loop.ErrBusy)
		}
		w.runAll(nil)
		if d := w.runOf("site"); d != nil && d.alive {
			w.fail("script: site started while web's run runs (two saves %v)", twoSaves)
		}
		if twoSaves {
			w.until(func() bool { return !old.alive })
			w.runAll(nil)
			w.request("start", "site")
		}
		if !w.until(w.fresh("site", nil)) {
			w.fail("script: site did not start once web's run was gone (two saves %v)", twoSaves)
		}
		w.raw("reload", "", func(id loop.WaiterID) loop.Event {
			return w.reloadTo(id, []loop.ServerDef{srv("web", 1)}, loop.Rename{}, "")
		})
		w.until(func() bool { return w.runOf("site") == nil || !w.runOf("site").alive })
		w.runAll(nil)
	}
}

func behaveExitKind(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	run := w.runOf("a")
	w.raw("reload", "", func(id loop.WaiterID) loop.Event {
		return w.reloadTo(id, []loop.ServerDef{task("a")}, loop.Rename{}, "")
	})
	w.runAll(nil)
	if !run.alive || w.runOf("a") != run {
		w.fail("script: a kind change interrupted the live run")
		return
	}
	w.childEnds(run, 0, 1000)
	w.runAll(nil)
	if v := w.view("a"); v.Status != loop.Exited || v.Note != loop.NoteExitedOnItsOwn || v.DoneAt != 0 {
		w.fail("script: ordinary exit after reload: %+v", v)
	}
}

func behaveReloadReadiness(w *world, wasTask bool) {
	w.request("start", "a")
	w.runAll(nil)
	before := w.runOf("a")
	next := srv("a", 0)
	next.Task = !wasTask
	w.raw("reload", "", func(id loop.WaiterID) loop.Event { return w.reloadTo(id, []loop.ServerDef{next}, loop.Rename{}, "") })
	w.ready("a")
	if w.runOf("a") != before || w.view("a").Ready == wasTask {
		w.fail("script: readiness did not follow the live run's launch kind")
	}
}

func behaveKindChange(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	run := w.runOf("a")
	w.down()
	w.defs[0].Task = !run.task
	w.boot()
	w.runAll(nil)
	w.expect(w.request("start-ready", "a"), loop.Busy)
	w.childEnds(run, 0, 1000)
	w.runAll(nil)
	if w.view("a").Done != run.task {
		w.fail("script: recovered exit lost its launch kind")
	}
}

func behaveReloadTaskSuccess(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	run := w.runOf("a")
	w.raw("reload", "", func(id loop.WaiterID) loop.Event {
		return w.reloadTo(id, []loop.ServerDef{srv("a", 0)}, loop.Rename{}, "")
	})
	w.childEnds(run, 0, 1000)
	w.runAll(nil)
	if !slices.ContainsFunc(w.disk.Servers, func(v loop.ImageServer) bool { return v.Name == "a" && v.Done }) {
		w.fail("script: the task's success was not saved")
	}
	w.crash()
	if v := w.view("a"); !v.Done || v.DoneAt == 0 {
		w.fail("script: the task's saved success was not recovered")
	}
}

func behaveReloadDeadline(w *world) {
	st := w.request("start-ready", "app")
	w.runAll(nil)
	w.raw("reload", "", func(id loop.WaiterID) loop.Event {
		return w.reloadTo(id, []loop.ServerDef{srv("a", 0), srv("app", 1, "a")}, loop.Rename{}, "")
	})
	w.until(func() bool { return w.waiters[st].replies > 0 })
	w.expectErr(st, loop.Failed, "dependency a did not become ready: a: not ready after 3m0s: still running")
}

func behaveReloadAuto(w *world) {
	w.request("start", "a")
	w.request("start", "db")
	w.runAll(nil)
	w.ready("db")
	w.request("start", "app")
	w.runAll(nil)
	app := w.runOf("app")
	w.raw("reload", "", func(id loop.WaiterID) loop.Event {
		return w.reloadTo(id, []loop.ServerDef{task("a"), srv("db", 1, "a"), onFailureOn("app", 2, "db")}, loop.Rename{}, "")
	})
	w.childEnds(app, 1, 1000)
	w.runAll(nil)
	w.at(w.now + loop.RestartDelay)
	w.runAll(nil)
	if w.view("app").WaitsFor != "a" {
		w.fail("script: automatic restart did not wait for the live ordinary prerequisite")
		return
	}
	w.ready("a")
	if !w.fresh("app", app)() {
		w.fail("script: automatic restart still waits after its live ordinary prerequisite became ready")
	}
}

func behaveReloadReplacement(w *world) {
	w.request("start", "a")
	w.request("start", "db")
	w.runAll(nil)
	w.ready("db")
	w.request("start", "app")
	w.runAll(nil)
	app := w.runOf("app")
	old := w.runOf("a")
	next := srv("a", 0)
	next.Digest = "2"
	w.raw("reload", "", func(id loop.WaiterID) loop.Event {
		return w.reloadTo(id, []loop.ServerDef{next, srv("db", 1, "a"), onFailureOn("app", 2, "db")}, loop.Rename{}, "")
	})
	w.childEnds(app, 1, 1000)
	w.runAll(func(e loop.Effect) bool {
		x, ok := e.(loop.WriteSignal)
		return ok && x.Run == old.id
	})
	w.at(w.now + loop.RestartDelay)
	if !old.alive || w.view("app").WaitsFor != "a" {
		w.fail("script: automatic restart did not wait for the ordinary replacement")
	}
}

func behaveStale(w *world) {
	w.request("start", "a")
	w.request("addcopy", "")
	w.request("start", copyDef.Name)
	w.runAll(nil)
	a, c := w.runOf("a"), w.runOf(copyDef.Name)
	w.raw("reload", "", func(id loop.WaiterID) loop.Event {
		return w.reloadTo(id, []loop.ServerDef{srv("a", 1)}, loop.Rename{}, "")
	})
	w.runAll(nil)
	if len(a.sigs) != 0 || len(c.sigs) != 0 {
		w.fail("script: an unchanged definition restarted a run")
	}
	changed := srv("a", 1)
	changed.Digest = "2"
	w.raw("reload", "", func(id loop.WaiterID) loop.Event {
		return w.reloadTo(id, []loop.ServerDef{changed}, loop.Rename{}, "g2")
	})
	if !w.until(func() bool { return w.fresh("a", a)() && w.fresh(copyDef.Name, c)() }) {
		w.fail("script: a changed launch did not restart a and the copy")
	}
	w.checkCurrent()
}

// behaveDismiss is the old core's copy dismissal.
func behaveDismiss(w *world) {
	w.request("addcopy", "")
	w.request("start", copyDef.Name)
	w.runAll(nil)
	c := w.runOf(copyDef.Name)
	st := w.request("dismiss", copyDef.Name)
	w.runAll(nil)
	w.expect(st, loop.OK)
	if c.alive || w.hasCopy {
		w.fail("script: the dismissed copy runs %v, is kept %v", c.alive, w.hasCopy)
	}
	again := w.request("addcopy", "")
	w.expect(again, loop.OK)
}

// The save adding the copy is still in flight when the user dismisses it.
func behaveDismissIdle(w *world) {
	w.runAll(nil)
	w.request("addcopy", "")
	st := w.request("dismiss", copyDef.Name)
	w.noReply(st)
	w.take(saves, saveOK)
	w.noReply(st)
	w.take(saves, saveFailBefore)
	w.expect(st, loop.SaveFailed)
}

// behaveDismissAgain: a copy is dismissed while its run will not stop,
// added again and dismissed again; the second dismiss waits for the old
// run and is answered by that run's deadline.
func behaveDismissAgain(w *world) {
	w.request("addcopy", "")
	w.request("start", copyDef.Name)
	w.runAll(nil)
	// The origin leaves and comes back: the old copy is dropped while its
	// run still stops, and a new copy of the name is added.
	w.raw("reload", "", func(id loop.WaiterID) loop.Event {
		return w.reloadTo(id, slices.DeleteFunc(slices.Clone(w.defs), func(d loop.ServerDef) bool { return d.Name == "a" }), loop.Rename{}, "")
	})
	w.runAll(writes)
	w.raw("reload", "", func(id loop.WaiterID) loop.Event { return w.reloadTo(id, defs, loop.Rename{}, "") })
	w.request("addcopy", "")
	st := w.request("dismiss", copyDef.Name)
	for range 50 {
		w.runAll(writes) // no signal reaches the old run
		if w.waiters[st].replies > 0 || w.bad != "" {
			break
		}
		var timer loop.EffectID
		for _, id := range w.outOrder {
			if _, ok := w.out[id].(loop.Arm); ok && (timer == 0 || w.due[id] < w.due[timer]) {
				timer = id
			}
		}
		if timer == 0 {
			break
		}
		w.now = max(w.now, w.due[timer])
		w.answer(timer, 0)
	}
	if wt := w.waiters[st]; wt.replies != 1 || w.now-wt.asked > ladderWait {
		w.fail("script: the dismiss of the new copy was answered %d times, %ds after it was asked", wt.replies, (w.now-wt.asked)/loop.Second)
	}
}

func behaveCopyReboot(w *world) {
	w.request("addcopy", "")
	w.request("start", copyDef.Name)
	w.runAll(nil)
	if !slices.ContainsFunc(w.disk.Copies, func(c loop.ImageCopy) bool { return c.Def.Name == copyDef.Name && c.Wanted }) {
		w.fail("script: the copy's intent is not saved")
	}
	w.reboot()
	w.until(func() bool { return false })
	if w.dirsOf(copyDef.Name) != 1 || w.hasCopy {
		w.fail("script: the copy came back after the reboot: %+v", w.view(copyDef.Name))
	}
}

func behaveDismissRetry(w *world) {
	w.request("addcopy", "")
	w.request("start", copyDef.Name)
	w.runAll(nil)
	first := w.request("dismiss", copyDef.Name)
	w.runAll(writes)
	w.at(w.now + ladderWait)
	w.runAll(writes)
	if wt := w.waiters[first]; wt.replies != 1 || wt.outcome.Kind == loop.OK {
		w.fail("script: the first dismiss has %d replies, outcome %+v", wt.replies, wt.outcome)
	}
	again := w.request("dismiss", copyDef.Name)
	if wt := w.waiters[again]; wt.replies == 1 && wt.outcome.Kind == loop.Unknown {
		w.fail("script: the copy could not be dismissed again")
	}
}

func behaveSchedule(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	a := w.runOf("a")
	a.stubborn = 1
	stop := w.request("stop", "a")
	w.runAll(nil)
	sched := w.request("schedule", "a")
	w.expect(sched, loop.OK)
	w.until(func() bool { return w.waiters[stop].replies > 0 })
	w.expect(stop, loop.OK)
}

func behaveRunChanged(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	a := w.runOf("a")
	st := w.raw("stop", "a", func(id loop.WaiterID) loop.Event {
		return loop.Stop{Name: "a", Record: w.recordOf("a"), Run: "e1-9", Waiter: id}
	})
	w.expectErr(st, loop.RunChanged, loop.ErrRunChanged)
	if !a.alive {
		w.fail("script: a Stop of another run stopped a")
	}
}

// behaveTerminalReplaced: a terminal admitted for a run writes on that
// run's proven connection only; once a Restart replaced the run, the
// terminal reaches no connection, and one admitted for the new run
// reaches the new run's.
func behaveTerminalReplaced(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	a, rec := w.runOf("a"), w.recordOf("a")
	reaches := func(run string) (string, bool) {
		n, ok := w.st.Terminal(rec, run)
		if !ok {
			return "", false
		}
		c := w.conns[n]
		if c == nil {
			return "", true
		}
		return c.run, true
	}
	if got, ok := reaches(a.id); !ok || got != a.id {
		w.fail("script: a terminal of the live run reaches %q (%v), want its own connection", got, ok)
		return
	}
	rs := w.request("restart", "a")
	if !w.until(func() bool { _, ok := w.st.Terminal(rec, w.runOf("a").id); return w.fresh("a", a)() && ok }) {
		w.fail("script: the Restart started no fresh run with a session")
		return
	}
	w.expect(rs, loop.OK)
	b := w.runOf("a")
	if got, ok := reaches(a.id); ok {
		w.fail("script: a terminal of the replaced run %s reaches the connection of run %q", a.id, got)
		return
	}
	if got, ok := reaches(b.id); !ok || got != b.id {
		w.fail("script: a terminal of the new run reaches %q (%v), want its own connection", got, ok)
	}
}

// behaveStopBackoffSaveHeld: a Stop of a server in restart backoff has no run
// to end; its answer waits for the save of its intent.
func behaveStopBackoffSaveHeld(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	w.childEnds(w.runOf("a"), 1, 1000)
	w.runAll(nil)
	if !w.view("a").RestartPending {
		w.fail("script: the crashed server is not in restart backoff")
		return
	}
	stop := w.request("stop", "a")
	w.runAll(saves)
	w.noReply(stop)
	w.take(saves, saveOK)
	w.expect(stop, loop.OK)
	w.runAll(nil)
}

// stopWithLiveNamesake leaves the first inventory run ended with its log
// read outstanding, and a second run of the same name still live.
func stopWithLiveNamesake(w *world, holdProbe bool) loop.WaiterID {
	w.request("start", "x")
	w.runAll(nil)
	old := w.runOf("x")
	w.down()
	live := *old
	live.id, live.alive = "later-run", false
	w.dirs[live.id] = &live
	w.boot()
	w.runAll(func(e loop.Effect) bool {
		return writes(e) || runEffectOf[rv.ProbeRun](live.id)(e)
	})
	stop := w.request("stop", "x")
	w.childEnds(old, 0, 1000)
	live.alive = true
	w.runAll(func(e loop.Effect) bool {
		return writes(e) || runEffectOf[rv.ReadLog](old.id)(e) || holdProbe && runEffectOf[rv.ProbeRun](live.id)(e)
	})
	w.noReply(stop)
	return stop
}

func behaveCloseLiveNamesake(w *world) {
	stop := stopWithLiveNamesake(w, false)
	w.request("close", "")
	w.at(w.now + loop.CloseWait)
	w.expect(stop, loop.NotStopped)
}

func behaveDeadlineLiveNamesake(w *world) {
	stop := stopWithLiveNamesake(w, true)
	w.fire(ladderWait)
	w.expect(stop, loop.NotStopped)
}

func behaveCloseNamesake(w *world) {
	w.request("start", "x")
	w.runAll(nil)
	old := w.runOf("x")
	w.raw("reload", "", func(id loop.WaiterID) loop.Event { return w.reloadTo(id, nil, loop.Rename{}, "") })
	w.raw("reload", "", func(id loop.WaiterID) loop.Event {
		return w.reloadTo(id, []loop.ServerDef{srv("x", 1)}, loop.Rename{}, "")
	})
	w.runAll(writes)
	st := w.request("stop", "x")
	w.runAll(writes)
	w.request("close", "")
	w.runAll(writes)
	w.at(w.now + loop.CloseWait)
	if !old.alive {
		w.fail("script: the old run of x ended")
	}
	if wt := w.waiters[st]; wt.replies != 1 || wt.outcome.Kind == loop.OK {
		w.fail("script: the Stop of x has %d replies, outcome %+v, with the old run alive", wt.replies, wt.outcome)
	}
}

func behaveRestoreEnabled(w *world) {
	w.request("start", "a")
	w.request("start", "c")
	w.runAll(nil)
	w.reboot()
	w.until(func() bool { return false })
	if w.dirsOf("a") != 2 || w.dirsOf("c") != 1 || w.view("c").Wanted {
		w.fail("script: after the reboot a has %d runs, c has %d and is wanted %v", w.dirsOf("a"), w.dirsOf("c"), w.view("c").Wanted)
	}
}

// behaveRebootStamp: a reboot leaves no end.json, so the end of the run it
// ended is stamped with the time the loop saw it, between the reboot and
// the answers that followed.
func behaveRebootStamp(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	w.ready("a")
	before := w.wallNow()
	w.reboot()
	w.until(func() bool { return false })
	if v := w.view("a"); v.SettledAt < before || v.SettledAt > w.wallNow() {
		w.fail("script: the reboot's end of a is stamped %d, not between %d and %d", v.SettledAt, before, w.wallNow())
	}
}

// behaveStopStamp: a Stop that ends a server which has no run left is
// stamped with the time the Stop was decided.
func behaveStopStamp(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	w.ready("a")
	w.childEnds(w.runOf("a"), 1, 1000)
	w.runAll(nil)
	asked := w.wallNow()
	st := w.request("stop", "a")
	w.noReply(st)
	w.take(saves, saveOK)
	w.expect(st, loop.OK)
	w.expect(w.request("stop", "a"), loop.OK)
	if v := w.view("a"); v.Status != loop.Stopped || v.SettledAt != asked {
		w.fail("script: the Stop of a with no run left a %s, stamped %d, not %d", v.Status, v.SettledAt, asked)
	}
}

func behaveStartOverReboot(w *world) {
	w.request("start", "c")
	w.runAll(nil)
	w.reboot()
	st := w.request("start", "c")
	w.runAll(nil)
	w.expect(st, loop.OK)
	if w.dirsOf("c") != 2 {
		w.fail("script: the start asked after the reboot left c with %d runs", w.dirsOf("c"))
	}
}

func behaveAttachedRestart(w *world) {
	w.request("start", "c")
	w.runAll(nil)
	w.crash()
	w.runAll(nil)
	w.crashAndRestart("c")
	if w.dirsOf("c") != 2 {
		w.fail("script: the crash of the attached run left c with %d runs", w.dirsOf("c"))
	}
}

func behaveDefCopy(w *world) {
	w.request("start", "app")
	w.runAll(nil)
	w.ready("db")
	id := w.view("app").Run
	r, _ := w.st.Run(id)
	r.Def.DependsOn[0] = "cache"
	if r, _ := w.st.Run(id); !slices.Equal(r.Def.DependsOn, []string{"db"}) {
		w.fail("script: changing a copy of the run changed its definition to %v", r.Def.DependsOn)
	}
}

// behaveConfigRead: a read of the file that fails publishes its revision
// with its error and keeps the applied configuration; a read that parses
// starts a new generation and clears the error.
func behaveConfigRead(w *world) {
	before := w.st.Applied()
	w.raw("read", "", func(id loop.WaiterID) loop.Event {
		return loop.ReadStatus{Rev: "rev-2", Err: "line 3: bad value", Waiter: id}
	})
	if a := w.st.Applied(); a.Rev != "rev-2" || a.Err != "line 3: bad value" || a.Global != before.Global || a.Gen != before.Gen {
		w.fail("script: a failed read left %+v, want its revision and error with the applied configuration kept from %+v", a, before)
	}
	w.raw("read", "", func(id loop.WaiterID) loop.Event {
		return loop.Reload{Rev: "rev-3", Global: &config.Config{}, Waiter: id}
	})
	if a := w.st.Applied(); a.Rev != "rev-3" || a.Err != "" || a.Gen != before.Gen+1 {
		w.fail("script: a read that parsed left %+v, want revision rev-3, no error, generation %d", a, before.Gen+1)
	}
}
