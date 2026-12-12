package check

import (
	"slices"
	"strings"
	"testing"
	"time"

	rv "github.com/padmk/portside/internal/supervisor/runview"

	"github.com/padmk/portside/internal/supervisor/loop"
)

// TestIdentity holds the scripts of record identity: a name reused after a
// removal is a new record, a run attaches to the record its spec names, a
// request decided for a removed record is refused or dropped, and an
// unreadable inventory entry is kept.
func TestIdentity(t *testing.T) {
	for _, c := range []struct {
		name string
		defs []loop.ServerDef
		run  func(*world)
	}{
		{"a removed record's run stays dropped across two restarts after its name is reused", []loop.ServerDef{srv("a", 1)}, idReuseTwoRestarts},
		{"a Stop decided for a removed record is refused as replaced", []loop.ServerDef{srv("a", 1)}, idStaleStopRefused},
		{"a Start decided for a removed record is refused as replaced", []loop.ServerDef{srv("a", 1)}, idStaleStartRefused},
		{"a background action decided for a removed record is dropped with a log line", []loop.ServerDef{srv("a", 1)}, idStaleWatchDropped},
		{"an exit saved before its settlement is applied once across two restarts", []loop.ServerDef{onFailure("a", 1)}, idExitSavedBeforeSettle},
		{"an exit committed before its settlement is applied once across two restarts", []loop.ServerDef{onFailure("a", 1)}, idExitCommittedBeforeSettle},
		{"a configured server added under a saved copy's name gets a record of its own", []loop.ServerDef{srv("a", 1)}, idCopyIDNotGiven},
		{"a Stop decided for a removed record reaches the run it still holds", []loop.ServerDef{srv("a", 1)}, idRemovedRunStoppable},
		{"a Stop that names no record is refused as unknown even when the name resolves now", []loop.ServerDef{srv("a", 1)}, idStopWithoutRecordRefused},
		{"a Start that names no record is refused as replaced once the name resolves", []loop.ServerDef{srv("a", 1)}, idStartWithoutRecordRefused},
		{"a server added while an unknown run holds nothing of it starts without waiting for that run", []loop.ServerDef{srv("a", 1)}, idUnrelatedServerNeverWaits},
		{"an exit keeps its code and end time across a restart under its record", []loop.ServerDef{srv("a", 1)}, idExitKeptAcrossRestart},
		{"an exit of a removed record stays with that record and not its replacement", []loop.ServerDef{srv("a", 1)}, idExitStaysWithRecord},
		{"a copy's definition and its record survive a restart", []loop.ServerDef{srv("a", 1)}, idCopyDefinitionKept},
		{"an end's time stays with its record across a restart", []loop.ServerDef{task("job")}, idEndTimeKept},
		{"hook results and the schedule are kept across a restart under their record", []loop.ServerDef{srv("a", 1)}, idHookResultsKeptAcrossRestart},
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

// replaceA removes the server a and adds it again: the next record of a.
func replaceA(w *world) {
	w.raw("reload", "", func(id loop.WaiterID) loop.Event { return w.reloadTo(id, nil, loop.Rename{}, "") })
	w.raw("reload", "", func(id loop.WaiterID) loop.Event {
		return w.reloadTo(id, []loop.ServerDef{srv("a", 1)}, loop.Rename{}, "")
	})
}

// replaceAWhenGone is replaceA, then everything runs until the removed
// record's run is released: a Start of the new record is admitted then.
func replaceAWhenGone(w *world) {
	replaceA(w)
	w.until(func() bool { return w.runOf("a") == nil })
}

// restart is a daemon's restart from the state file and the directories.
func restart(w *world) {
	w.down()
	w.boot()
	w.runAll(nil)
}

// viewWithRun is the record view of run, nil for none.
func viewWithRun(w *world, run string) *loop.View {
	for _, v := range w.st.Views() {
		if v.Run == run {
			return &v
		}
	}
	return nil
}

// idReuseTwoRestarts: a runs under its first record; the server is removed
// and added again; at a restart the old run, still alive, is a dropped
// record of its own; once it is gone the new record is started, and after
// a second restart it is the one the name resolves to and the state file
// wants.
func idReuseTwoRestarts(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	old := w.runOf("a")
	oldRun, oldRec := old.id, old.rid
	old.stubborn = 3 // the removed run is still alive at the restart
	replaceA(w)
	// The new record waits for the old run: a Start is answered busy.
	w.expectErr(w.request("start", "a"), loop.Busy, loop.ErrBusy)
	w.runAll(writes)
	w.down()
	w.boot()
	if v := viewWithRun(w, oldRun); v != nil && !v.Dropped {
		w.fail("script: the run %s of the removed record attached to a record at the restart", oldRun)
	}
	if v := viewWithRun(w, oldRun); v != nil && v.ID != loop.RecordID(oldRec) {
		w.fail("script: the removed run %s is kept under record %s, not its own %s", oldRun, v.ID, oldRec)
	}
	w.until(func() bool { return w.runOf("a") == nil })
	w.request("start", "a")
	w.runAll(nil)
	restart(w)
	if cur := w.view("a"); cur.ID == "" || loop.RecordID(oldRec) == cur.ID {
		w.fail("script: the re-added a has the record of its removed run %s", oldRun)
	}
	if v := viewWithRun(w, oldRun); v != nil && !v.Dropped {
		w.fail("script: the run %s of the removed record attached to a record after two restarts", oldRun)
	}
	if v := viewWithRun(w, oldRun); v != nil && v.Dropped && v.ID != loop.RecordID(oldRec) {
		w.fail("script: the removed run %s is kept under record %s, not its own %s", oldRun, v.ID, oldRec)
	}
	if cur := w.view("a"); cur.ID == "" || cur.ID == loop.RecordID(oldRec) || !cur.Wanted {
		w.fail("script: after two restarts a resolves to %+v, not its wanted record", cur)
	}
}

// idStaleStopRefused: a Stop decided for the record a had before it was
// removed and added again is refused, and the new record keeps running.
func idStaleStopRefused(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	stale := w.recordOf("a")
	replaceAWhenGone(w)
	w.request("start", "a")
	w.runAll(nil)
	before := w.runOf("a")
	st := w.raw("stop", "a", func(id loop.WaiterID) loop.Event {
		return loop.Stop{Name: "a", Record: stale, Waiter: id}
	})
	w.expect(st, loop.Replaced)
	w.runAll(nil)
	if !before.alive || w.runOf("a") != before {
		w.fail("script: a refused Stop stopped the record it was not decided for")
	}
}

// idStaleWatchDropped: a watch restart and a schedule decided for the old
// record are dropped with a log line, and the new record's run is left alone.
func idStaleWatchDropped(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	stale := w.recordOf("a")
	old := w.runOf("a")
	replaceAWhenGone(w)
	w.request("start", "a")
	w.runAll(nil)
	cur := w.runOf("a")
	o := w.stepOut(loop.WatchRestart{Name: "a", Record: stale, Run: old.id})
	if !effectIn(o, isLog) {
		w.fail("script: a watch restart of a removed record was not logged")
	}
	o = w.stepOut(loop.Start{Name: "a", Record: stale, Trigger: loop.TriggerSchedule})
	if !effectIn(o, isLog) {
		w.fail("script: a schedule of a removed record was not logged")
	}
	w.runAll(nil)
	if w.runOf("a") != cur || !cur.alive {
		w.fail("script: a background action of a removed record touched the new record's run")
	}
}

// isLog holds a Log effect.
func isLog(e loop.Effect) bool {
	_, ok := e.(loop.Log)
	return ok
}

// idExitSavedBeforeSettle: a run's exit is saved in the state file while its
// settlement is still pending, then the daemon restarts twice. The exit is
// applied once: its crash is counted once, its retry is spent once, and its
// ledger key is kept once, and the restarts agree with the file.
func idExitSavedBeforeSettle(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	d := w.runOf("a")
	w.childEnds(d, 1, 1000)
	pending := either(saves, runEffectOf[rv.CreateSettled](""))
	w.runAll(pending)
	restart(w)
	restart(w)
	exitAppliedOnce(w, d.id)
}

// idExitCommittedBeforeSettle: a run's exit is committed in the state file
// while its settlement is still pending, then the daemon restarts twice.
// The exit is applied once, as in idExitSavedBeforeSettle.
func idExitCommittedBeforeSettle(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	d := w.runOf("a")
	w.childEnds(d, 1, 1000)
	w.runAll(runEffectOf[rv.CreateSettled](""))
	if w.disk == nil || slices.Index(w.disk.Applied, d.id) < 0 {
		w.fail("script: the exit of %s is not committed while its settlement is pending: %+v", d.id, w.disk)
		return
	}
	restart(w)
	restart(w)
	exitAppliedOnce(w, d.id)
}

// exitAppliedOnce checks the state file after restarts: the exit of run id
// counted one crash and spent one retry of a's budget, and its ledger key
// is kept once.
func exitAppliedOnce(w *world, id string) {
	if w.disk == nil {
		w.fail("script: no state file after two restarts")
		return
	}
	crashes, retries := 0, 0
	for _, e := range w.disk.Servers {
		if e.Name == "a" {
			crashes, retries = e.Crashes, e.Retries
		}
	}
	if crashes != 1 {
		w.fail("script: the state file counts %d crashes of a after its one exit", crashes)
	}
	if retries != 1 {
		w.fail("script: the state file spends %d retries of a's budget on its one exit, want 1", retries)
	}
	if n := slices.Index(w.disk.Applied, id); n < 0 || slices.Index(w.disk.Applied[n+1:], id) >= 0 {
		w.fail("script: the exit of %s is not in the ledger once: %v", id, w.disk.Applied)
	}
}

// idStaleStartRefused: a Start decided for the record a had before it was
// removed and added again is refused, and the new record is left alone.
func idStaleStartRefused(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	stale := w.recordOf("a")
	replaceAWhenGone(w)
	w.request("start", "a")
	w.runAll(nil)
	cur := w.runOf("a")
	st := w.raw("start", "a", func(id loop.WaiterID) loop.Event {
		return loop.Start{Name: "a", Record: stale, Waiter: id}
	})
	w.expect(st, loop.Replaced)
	w.runAll(nil)
	if w.runOf("a") != cur || !cur.alive {
		w.fail("script: a refused Start touched the new record's run")
	}
}

// idCopyIDNotGiven: a configured server added while the daemon is down under
// the name of a saved copy is a new record, not the copy's record with its
// run and history.
func idCopyIDNotGiven(w *world) {
	w.request("addcopy", "")
	w.request("start", copyDef.Name)
	w.runAll(nil)
	c := w.runOf(copyDef.Name)
	copyRec := w.recordOf(copyDef.Name)
	w.down()
	w.last[copyDef.Name] = lastReq{} // the saved request is not this daemon's
	w.defs = append(slices.Clone(w.defs), srv(copyDef.Name, 7))
	w.boot()
	w.runAll(nil)
	for _, v := range w.st.Views() {
		if v.Name == copyDef.Name && v.Origin == "" && !v.Dropped && v.ID == copyRec {
			w.fail("script: the configured %s took the record %s of the saved copy", v.Name, copyRec)
		}
	}
	if v := viewWithRun(w, c.id); v != nil && v.Origin == "" {
		w.fail("script: the copy's run %s is attached to a configured server", c.id)
	}
}

// idRemovedRunStoppable: a Stop decided for the record of a removed server,
// whose run still runs, is applied to that run and not refused because
// the name now resolves to another record.
func idRemovedRunStoppable(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	stale := w.recordOf("a")
	old := w.runOf("a")
	replaceA(w)
	st := w.raw("stop", "a", func(id loop.WaiterID) loop.Event {
		return loop.Stop{Name: "a", Record: stale, Waiter: id}
	})
	w.until(func() bool { return w.waiters[st].replies > 0 })
	if got := w.waiters[st]; got.outcome.Kind == loop.Replaced {
		w.fail("script: a Stop decided for the removed record %s of a was refused as replaced", stale)
	}
	w.until(func() bool { return !old.alive })
	if old.alive {
		w.fail("script: the removed run %s survived a Stop decided for its record", old.id)
	}
}

// idStopWithoutRecordRefused: a Stop that names no record is refused as
// unknown, and the run of the name, which resolves now, is left alone.
func idStopWithoutRecordRefused(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	a := w.runOf("a")
	st := w.raw("stop", "a", func(id loop.WaiterID) loop.Event {
		return loop.Stop{Name: "a", Waiter: id}
	})
	w.expect(st, loop.Unknown)
	w.runAll(nil)
	if !a.alive || !w.view("a").Wanted {
		w.fail("script: a Stop that named no record stopped the record the name resolves to")
	}
}

// idStartWithoutRecordRefused: a Start whose caller saw no record for the
// name is refused as replaced once the name resolves, and nothing starts.
func idStartWithoutRecordRefused(w *world) {
	st := w.raw("start", "a", func(id loop.WaiterID) loop.Event {
		return loop.Start{Name: "a", Waiter: id}
	})
	w.expect(st, loop.Replaced)
	w.runAll(nil)
	if v := w.view("a"); v.Wanted || v.Run != "" {
		w.fail("script: a Start that named no record started the record the name resolves to: %+v", v)
	}
}

// idUnrelatedServerNeverWaits: an unknown run holds the name a. A server c
// added afterwards starts at once: nothing waits for the unknown run.
func idUnrelatedServerNeverWaits(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	d := w.runOf("a")
	d.unreadable = true
	restart(w)
	w.raw("reload", "", func(id loop.WaiterID) loop.Event {
		return w.reloadTo(id, []loop.ServerDef{srv("a", 1), srv("c", 3)}, loop.Rename{}, "")
	})
	st := w.request("start", "c")
	w.runAll(nil)
	if got := w.waiters[st]; got.outcome.Kind != loop.OK {
		w.fail("script: a server added beside the unknown run %s did not start: %+v", d.id, got.outcome)
	}
}

// idExitKeptAcrossRestart: a's run exits with code 3; after a restart the
// same record shows the same exit code and end time.
func idExitKeptAcrossRestart(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	w.childEnds(w.runOf("a"), 3, 1000)
	w.runAll(nil)
	before := w.view("a")
	if !before.LastExit.Known || before.LastExit.Code != 3 || before.LastExit.At == 0 {
		w.fail("script: the exit of a is %+v, not code 3 with its end time", before.LastExit)
	}
	restart(w)
	if after := w.view("a"); after.ID != before.ID || after.LastExit != before.LastExit {
		w.fail("script: after a restart a is record %s with exit %+v, not record %s with %+v",
			after.ID, after.LastExit, before.ID, before.LastExit)
	}
}

// idExitStaysWithRecord: a's run is still ending when a is removed and
// added again; its exit is recorded on the removed record, and the new
// record of a has no exit.
func idExitStaysWithRecord(w *world) {
	w.request("start", "a")
	w.runAll(nil)
	old := w.runOf("a")
	replaceA(w)
	w.childEnds(old, 3, 1000)
	w.runAll(nil)
	if cur := w.view("a"); cur.LastExit != (loop.ExitFact{}) {
		w.fail("script: the exit of the removed record of a went to its replacement: %+v", cur.LastExit)
	}
}

// idHookResultsKeptAcrossRestart: a's record holds two crashes with the
// incident they opened, and its schedule; after a restart the same record
// holds the same results.
func idHookResultsKeptAcrossRestart(w *world) {
	id := w.recordOf("a")
	at := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	w.step(loop.HookCrashed{Record: id, Incident: "on_crash", Since: at.UnixNano()})
	w.step(loop.HookCrashed{Record: id, Incident: "on_crash", Since: at.Add(time.Minute).UnixNano()})
	w.step(loop.SetSchedule{Record: id, Expr: "0 9 * * *", Next: at.Add(time.Hour).UnixNano()})
	w.step(loop.ScheduleRan{Record: id, At: at.UnixNano()})
	w.runAll(nil)
	before := w.view("a")
	if before.Hooks != (loop.HookState{Streak: 2, Incident: "on_crash", Since: at.UnixNano()}) ||
		before.Schedule != (loop.ScheduleState{Expr: "0 9 * * *", Next: at.Add(time.Hour).UnixNano(), Last: at.UnixNano()}) {
		w.fail("script: a holds hooks %+v and schedule %+v before the restart", before.Hooks, before.Schedule)
	}
	restart(w)
	if after := w.view("a"); after.ID != id || after.Hooks != before.Hooks || after.Schedule != before.Schedule {
		w.fail("script: after a restart a is record %s with hooks %+v and schedule %+v, not record %s with %+v and %+v",
			after.ID, after.Hooks, after.Schedule, id, before.Hooks, before.Schedule)
	}
}

// copyDefinition stands for the definition the shell gives a copy.
var copyDefinition = `{"origin":"a"}`

// idCopyDefinitionKept: a temporary copy keeps the definition it was
// admitted with, under its record, across a restart.
func idCopyDefinitionKept(w *world) {
	w.raw("addcopy", "", func(id loop.WaiterID) loop.Event {
		return loop.AddCopy{Origin: "a", Def: copyDef, Definition: copyDefinition, Waiter: id}
	})
	w.runAll(nil)
	before := w.view(copyDef.Name)
	restart(w)
	if after := w.view(copyDef.Name); after.ID != before.ID || after.Definition != copyDefinition {
		w.fail("script: after a restart the copy is record %s with definition %s, not record %s with %s",
			after.ID, after.Definition, before.ID, before.Definition)
	}
}

// idEndTimeKept: a task's run ends with its time; after a restart the same
// record keeps the time of its latest end and of its success.
func idEndTimeKept(w *world) {
	w.request("start", "job")
	w.runAll(nil)
	w.childEnds(w.runOf("job"), 0, 1000)
	w.runAll(nil)
	before := w.view("job")
	if before.SettledAt == 0 || before.DoneAt == 0 {
		w.fail("script: the end of job is at %d and its success at %d, not both set", before.SettledAt, before.DoneAt)
	}
	restart(w)
	if after := w.view("job"); after.ID != before.ID || after.SettledAt != before.SettledAt || after.DoneAt != before.DoneAt {
		w.fail("script: after a restart job is %+v, not %+v", after, before)
	}
}
