package check

import (
	"slices"
	"strconv"
	"strings"

	"github.com/padmk/portside/internal/supervisor/loop"
)

// The invariants, each written from the user's requests and the world's
// facts:
//
//	I1  at most one running child per server and per port
//	I2  a Stop answered OK: no child of its server runs and the state
//	    file does not want it
//	I3  every waiter is answered at most once, and every waiter of a
//	    daemon that closed is answered
//	I4  a run is staged only for a server the state file wants
//	I5  every state file counts, per server, exactly the crashed runs its
//	    ledger lists
//	I6  every settled run that ran is in the state file's ledger
//	I7  on_crash fires at most once per run, and only for a crash
//	I8  no signal is written while the user's last request for its server
//	    is a Start (a stop-all excepted)
//	I9  nothing is staged, published or launched once Close was asked, and
//	    nothing at all once the daemon closed
//	I10 no lock is released while an effect uses it, and no effect uses a
//	    released lock
//	I11 a daemon whose Close finished holds no lock and no socket
//	I12 the executor, which has no queue, never holds two frame writes
//	    for one connection or two saves
//	I14 a Start answered OK: a published run of its server has a
//	    connection whose last status the daemon read showed its child
//	    running
//	I15 a shim never executes a signal of the ladder twice, nor one
//	    below one it executed
//	I16 a Stop asked while a child of its server ran, a Shutdown and a
//	    Close are answered by their deadlines on the fake clock
//	I13 after a crash a server is started again at most MaxRetries
//	    times in a row with no request of the user's (a run longer than
//	    LongRun starts a new round)
//	I17 on_recover fires only for a run a check reported ready, once
//	I18 a run is staged only once each prerequisite is ready: a task's
//	    latest run exited 0 (for an automatic restart only a direct
//	    one's), a server's run was last reported ready and the last
//	    status read on its open connection showed its child running
//	I19 a target of a Restart gets no new run while a run it or the
//	    other targets had at the Restart still runs
//	I20 a run is staged only for a record the loop holds, with its
//	    current port
//	I21 no state file lists a temporary copy as wanted
//	I22 a temporary copy is staged only under the boot of its last
//	    start request
//	I23 a record a reload added gets no run while a run of a record
//	    dropped before it was added still runs, whatever its name (D52)
//	I24 a start fails for waiting too long for a prerequisite only for
//	    one its server needs and, for a server, only after it was not
//	    ready for DependencyWait; an automatic restart never fails on a
//	    task the user never asked for or stopped whose latest run exited
//	    0 and is settled, with no start of it failed since
//	I25 a task no one asked for and the state file did not want at the
//	    daemon's start runs again only for a start that is not an
//	    automatic restart (an automatic restart needs no fresh run of it)
//	I26 only another reservation of the same nonzero port blocks a start
//	I27 a start never fails on a Stop of a prerequisite the user asked
//	    before it (decision 6)
//	I28 a dismiss of a shown copy that did not stop the copy's own run
//	    leaves it addressable, and a copy an earlier boot left is kept only while
//	    a run of it is left
//	I29 a disabled server is staged only for a start asked of this
//	    daemon, of it or of a server that needs it, or for a restored
//	    server that needs it, or for the restart of a child that ended
//	    under it: a restore launches enabled servers only
//	I31 a Start, Stop or Restart a server's view offers is not answered
//	    busy, and a Restart of a running server its view does not offer
//	    is
//	I32 a Start or Restart is answered Accepted only when it does not
//	    wait for readiness, its server depends on others, and only in
//	    the step that took it
//	L4  a daemon left quiet runs no child of a definition that changed
//	    or left while it ran (a child of an earlier daemon excepted: its
//	    definition is not on record)

func (w *world) onEmit(e loop.Effect) {
	if w.st.Closed() {
		if _, ok := e.(loop.Arm); !ok {
			w.fail("I9: %s emitted after the daemon closed", describe(e))
		}
	}
	for _, id := range w.outOrder {
		o := w.out[id]
		if id == e.EffectID() {
			continue
		}
		switch x := e.(type) {
		case loop.WriteSignal:
			if y, ok := o.(loop.WriteSignal); ok && y.Conn == x.Conn {
				w.fail("I12: %s while %s is outstanding", describe(e), describe(o))
			}
		case loop.Save:
			if _, ok := o.(loop.Save); ok {
				w.fail("I12: %s while %s is outstanding", describe(e), describe(o))
			}
		}
	}
	switch x := e.(type) {
	case loop.Save:
		w.checkGhostCopy(x.Image)
	case loop.WriteSignal:
		d := w.dirs[x.Run]
		if d != nil && w.last[d.server].kind == reqStart && !w.shutAll && !d.exempt {
			w.fail("I8: signal %d to %s written while the last request for %s is a Start", x.Sig, x.Run, d.server)
		}
	case loop.StartFailed:
		w.checkDependencyDeadline(x)
		w.checkPortConflict(x)
		w.checkStopOrder(x)
		w.failSeq[x.Server] = w.nextSeq
		delete(w.barrier, x.Server) // its start ended: no barrier holds the next one
	case loop.Stage:
		w.checkStaged(x)
	case loop.Publish, loop.Fork:
		if w.closeAsked {
			w.fail("I9: %s after Close", describe(e))
		}
	}
}

func (w *world) onReply(r loop.Reply) {
	wt := w.waiters[r.Waiter]
	if wt == nil {
		w.fail("I3: a reply to unknown waiter %d", r.Waiter)
		return
	}
	wt.replies++
	wt.outcome = r.Outcome
	w.log("reply w%d (%s %s): %d %s", r.Waiter, wt.kind, wt.server, r.Outcome.Kind, r.Outcome.Err)
	if wt.replies > 1 {
		w.fail("I3: waiter %d (%s %s) answered twice", r.Waiter, wt.kind, wt.server)
	}
	if w.last[wt.server].waiter == r.Waiter && r.Outcome.Kind != loop.Accepted {
		// An accepted start is still owed: it goes on.
		w.owed[wt.server] = false
	}
	w.checkAccepted(wt, r)
	if k := r.Outcome.Kind; (k == loop.Refused || k == loop.Unknown || k == loop.Busy) && w.last[wt.server].waiter == r.Waiter {
		w.last[wt.server] = wt.prev
	}
	if (wt.kind == "start" || wt.kind == "restart") && r.Outcome.Kind == loop.OK && !w.taskDone(wt.server) &&
		!slices.ContainsFunc(w.connIDs(), func(id uint64) bool {
			c := w.conns[id]
			d := w.dirs[c.run]
			return c.running && d != nil && d.server == wt.server && d.state == published
		}) {
		w.fail("I14: Start of %s answered OK while no run of it was read running", wt.server)
	}
	if o := r.Outcome; o.Kind == loop.Failed && o.Dependency != "" && strings.HasSuffix(o.Err, ": stopped") {
		if l := w.last[o.Dependency]; l.kind == reqStop && l.waiter < r.Waiter {
			w.fail("I27: %s %s failed on the Stop of %s (w%d), asked before it", wt.kind, wt.server, o.Dependency, l.waiter)
		}
	}
	switch k := r.Outcome.Kind; {
	case wt.kind == "addcopy" && k == loop.OK:
		w.copyAdded = w.bootID
	case wt.kind == "dismiss" && k == loop.NotStopped && wt.copyShown && !w.hasCopy && w.runsOf(copyDef.Name, wt.gen) &&
		w.originDropped < r.Waiter:
		w.fail("I28: the dismiss of %s ended %d and the copy is gone", wt.server, k)
	}
	if wt.kind == "start-ready" && r.Outcome.Kind == loop.OK && !w.taskDone(wt.server) &&
		!slices.ContainsFunc(w.dirIDs(), func(id string) bool {
			d := w.dirs[id]
			return d.server == wt.server && d.state == published && !d.task && d.told
		}) {
		w.fail("I14: Start of %s until ready answered OK while no run of it was reported ready", wt.server)
	}
	if (wt.kind == "stop" || wt.kind == "dismiss") && r.Outcome.Kind == loop.OK {
		for _, id := range w.dirIDs() {
			if d := w.dirs[id]; d.server == wt.server && d.alive {
				w.fail("I2: Stop of %s answered OK while its run %s runs", wt.server, id)
			}
		}
		if w.disk != nil && slices.Contains(w.disk.Wanted, w.recordOf(wt.server)) {
			w.fail("I2: Stop of %s answered OK while the state file wants it", wt.server)
		}
	}
}

// checkAccepted checks I32 for the reply r to wt.
func (w *world) checkAccepted(wt *waiter, r loop.Reply) {
	if r.Outcome.Kind != loop.Accepted {
		return
	}
	def, ok := w.defOf(wt.server)
	switch {
	case wt.kind != "start" && wt.kind != "restart" && wt.kind != "start-together":
		w.fail("I32: %s %s answered Accepted", wt.kind, wt.server)
	case !ok || len(def.DependsOn) == 0:
		w.fail("I32: %s of %s, which depends on nothing, answered Accepted", wt.kind, wt.server)
	case wt.admitted:
		w.fail("I32: %s of %s answered Accepted after the step that took it", wt.kind, wt.server)
	}
}

// checkState checks the invariants of the world's state after every
// action.
func (w *world) checkState() {
	w.followReady()
	servers, ports := map[string]string{}, map[int]string{}
	for _, id := range w.dirIDs() {
		d := w.dirs[id]
		if d.settled && d.child && !d.rebooted && (w.disk == nil || !slices.Contains(w.disk.Applied, id)) {
			w.fail("I6: %s is settled and the state file's ledger lacks it", id)
		}
		if !d.alive {
			continue
		}
		if o, ok := servers[d.server]; ok {
			w.fail("I1: %s and %s of %s run at once", o, id, d.server)
		}
		servers[d.server] = id
		if d.port != 0 {
			if o, ok := ports[d.port]; ok {
				w.fail("I1: %s and %s on port %d run at once", o, id, d.port)
			}
			ports[d.port] = id
		}
	}
}

// checkImage is I5 and I21 for a state file just written. A record that
// went and came back starts its count anew, so the count lies between
// the crashes of its name's current generation and those of every one.
func (w *world) checkImage(img loop.Image) {
	for _, e := range img.Servers {
		all, cur := 0, 0
		for _, id := range img.Applied {
			if d := w.dirs[id]; d != nil && d.server == e.Name && crashed(d) {
				all++
				if d.gen == w.gen[e.Name] {
					cur++
				}
			}
		}
		if e.Crashes < cur || e.Crashes > all {
			w.fail("I5: the state file counts %d crashes of %s and its ledger lists %d (%d of this record)", e.Crashes, e.Name, all, cur)
		}
	}
	if slices.Contains(img.Wanted, w.recordOf(copyDef.Name)) {
		w.fail("I21: the state file wants the temporary copy %s", copyDef.Name)
	}
}

// checkGhostCopy is I28 for an image the loop composes: a copy an earlier
// boot left is kept only while a run of it is (the loop learns that a
// removed directory is gone with the result).
func (w *world) checkGhostCopy(img loop.Image) {
	held := slices.ContainsFunc(w.dirIDs(), func(id string) bool { d := w.dirs[id]; return d.server == copyDef.Name && d.state != gone }) ||
		w.view(copyDef.Name).Run != ""
	if w.copyAdded != w.bootID && w.copyAsked != w.bootID && !held && slices.ContainsFunc(img.Copies, func(c loop.ImageCopy) bool { return c.Def.Name == copyDef.Name }) {
		w.fail("I28: the state file keeps the copy an earlier boot left, with no run of it")
	}
}

// diskWants says the state file wants server.
// recordSaved says the state file on disk keeps the record id as wanted
// (a copy by its own entry).
func (w *world) recordSaved(id loop.RecordID, server string) bool {
	if w.disk == nil || id == "" {
		return false
	}
	if server == copyDef.Name {
		return slices.ContainsFunc(w.disk.Copies, func(c loop.ImageCopy) bool { return c.ID == id && c.Wanted })
	}
	return slices.Contains(w.disk.Wanted, id)
}

func (w *world) diskWants(server string) bool {
	if w.disk == nil {
		return false
	}
	if server == copyDef.Name {
		return slices.ContainsFunc(w.disk.Copies, func(c loop.ImageCopy) bool { return c.ID == w.recordOf(server) && c.Wanted })
	}
	return slices.Contains(w.disk.Wanted, w.recordOf(server))
}

// taskDone says the latest run was a task that exited 0.
func (w *world) taskDone(server string) bool {
	d := w.latest(server)
	return d != nil && d.task && d.end != nil && d.end.code == 0 && !d.end.stopped
}

// latest is the server's last staged dir the loop did not give up
// before its launch.
func (w *world) latest(server string) *dir {
	var out *dir
	for _, d := range w.dirs {
		if d.server == server && !d.discarded && (out == nil || d.seq > out.seq) {
			out = d
		}
	}
	return out
}

// checkStage is I18 to I20, I22, I23 and I25, for a run about to be staged.
func (w *world) checkStage(y loop.Launch) {
	def, ok := w.defOf(y.Name)
	if !ok || def.Port != y.Port {
		w.fail("I20: %s staged with port %d, and its definition is %+v (held %v)", y.Name, y.Port, def, ok)
		return
	}
	if !w.recordSaved(y.Record, y.Name) {
		w.fail("I30: %s staged for record %s before the state file saved that record", y.Name, y.Record)
	}
	if !def.Enabled && w.askedIn[y.Name] != w.epoch && !w.neededBy(y.Name) && !(w.autoDue[y.Name] && w.autoIn[y.Name] == w.epoch) {
		w.fail("I29: disabled %s staged while this daemon was not asked for it or a server that needs it", y.Name)
	}
	if y.Name == copyDef.Name && w.copyBoot != w.bootID {
		w.fail("I22: the temporary copy is staged under boot %d, asked under %d", w.bootID, w.copyBoot)
	}
	for _, id := range w.barrier[y.Name] {
		if w.dirs[id].alive {
			w.fail("I19: %s staged while %s of the restart still runs", y.Name, id)
		}
	}
	delete(w.barrier, y.Name)
	for _, id := range w.lineage[y.Name] {
		if w.dirs[id].alive {
			w.fail("I23: %s staged while %s of a record dropped before it was added still runs", y.Name, id)
		}
	}
	delete(w.lineage, y.Name)
	auto := w.autoDue[y.Name]
	w.autoDue[y.Name] = false
	if def.Task && !w.owed[y.Name] && !w.restored[y.Name] && w.onlyAuto(y.Name) {
		w.fail("I25: task %s runs again for automatic restarts alone", y.Name)
	}
	for _, n := range w.chain(def) {
		p, ok := w.defOf(n)
		task := p.Task
		if d := w.runOf(n); d != nil && d.gen == w.gen[n] && d.alive && d.digest == p.Digest && d.port == p.Port {
			task = d.task
		}
		switch {
		case ok && task && auto && !slices.Contains(def.DependsOn, n):
			// An automatic restart needs only its direct tasks.
		case !ok:
			w.fail("I18: %s staged while its prerequisite %s is not configured", y.Name, n)
		case task:
			if !w.taskDone(n) {
				w.fail("I18: %s staged while its prerequisite task %s is not done", y.Name, n)
			}
		case !w.serverReady(n):
			w.fail("I18: %s staged while its prerequisite %s has no run reported ready and read running", y.Name, n)
		}
	}
}

// onlyAuto says every wanted server that needs task n is due an
// automatic restart no request of the user's took over, which needs no
// fresh run of a task, and at least one is.
func (w *world) onlyAuto(n string) bool {
	some := false
	for _, d := range w.defs {
		if d.Name == n || !slices.Contains(w.chain(d), n) || !w.diskWants(d.Name) && !w.owed[d.Name] {
			continue
		}
		if !w.autoDue[d.Name] || w.owed[d.Name] || w.startWaits(d.Name) {
			return false
		}
		some = true
	}
	return some
}

// neededBy says a server other than n that needs n is wanted, or was
// when this daemon started.
func (w *world) neededBy(n string) bool {
	return slices.ContainsFunc(w.defs, func(d loop.ServerDef) bool {
		return d.Name != n && slices.Contains(w.chain(d), n) && (w.diskWants(d.Name) || w.restored[d.Name])
	})
}

// startWaits says a start of name asked in this epoch is not answered
// yet: it takes an automatic restart of name over, from its own time.
func (w *world) startWaits(name string) bool {
	for _, wt := range w.waiters {
		if wt.epoch == w.epoch && wt.replies == 0 && wt.kind != "stop" && wt.kind != "dismiss" &&
			slices.Contains(strings.Split(wt.server, "+"), name) {
			return true
		}
	}
	return false
}

// runsOf says a run directory of the record of name in generation gen
// is left.
func (w *world) runsOf(name string, gen int) bool {
	for _, d := range w.dirs {
		if d.server == name && d.record == gen && d.state != gone {
			return true
		}
	}
	return false
}

// serverReady says a run of server n, of its record's current
// generation, was last reported ready and the last status read on its
// open connection showed its child running.
func (w *world) serverReady(n string) bool {
	return slices.ContainsFunc(w.connIDs(), func(id uint64) bool {
		c := w.conns[id]
		d := w.dirs[c.run]
		return c.held && c.running && d != nil && d.server == n && d.state == published && !d.task && d.told && d.gen == w.gen[n]
	})
}

// followReady records when each server was last ready as a
// prerequisite (I24): the loop shows it ready, and the last status read
// on its connection showed its child running. A task's success counts
// only for the starts requested before it, so tasks are left out.
func (w *world) followReady() {
	for _, v := range w.st.Views() {
		def, ok := w.defOf(v.Name)
		if !ok || v.Dropped || def.Task {
			continue
		}
		if v.Ready && !v.Starting && w.serverReady(v.Name) {
			w.readyAt[v.Name] = w.now
		}
	}
}

// checkPortConflict is I26 for a conflict detected by the loop. A
// staging still outstanding can hold a port before it has a directory.
func (w *world) checkPortConflict(x loop.StartFailed) {
	portText, other, ok := strings.Cut(x.Err, " is in use by ")
	if !ok || !strings.HasPrefix(portText, "port ") {
		return
	}
	def, configured := w.defOf(x.Server)
	if !configured || def.Port == 0 || portText != "port "+strconv.Itoa(def.Port) || other == x.Server {
		w.fail("I26: %s refused for an invalid port conflict: %s", x.Server, x.Err)
		return
	}
	for _, d := range w.dirs {
		if d.state != gone && d.server == other && d.port == def.Port {
			return
		}
	}
	holds := func(e loop.Effect) bool {
		switch x := e.(type) {
		case loop.Stage:
			return x.Launch.Port == def.Port && x.Launch.Name == other
		case loop.Discard:
			// A failed rename holds the reservation until the cleanup
			// answer, even after the worker removed the directory.
			d := w.dirs[x.Run]
			return d != nil && d.port == def.Port && d.server == other
		}
		return false
	}
	for _, e := range w.out {
		if holds(e) {
			return
		}
	}
	for _, p := range w.parked {
		if holds(p.effect) {
			return
		}
	}
	w.fail("I26: %s refused for a port no other run holds: %s", x.Server, x.Err)
}

// checkStopOrder is I27 for the failure of a user's start that is still
// owed, also one whose waiter was answered Accepted: it never fails on a
// Stop of a prerequisite asked before it. A failure at the dependency
// deadline is left out: the start that fails there may be an automatic
// restart that followed the run the request joined (I24 covers it).
func (w *world) checkStopOrder(x loop.StartFailed) {
	n, rest, ok := strings.Cut(strings.TrimPrefix(x.Err, "dependency "), " ")
	st := w.last[x.Server]
	if !ok || !strings.HasPrefix(x.Err, "dependency ") || !strings.HasSuffix(rest, ": stopped") || strings.Contains(rest, "not ready after") ||
		st.kind != reqStart || !w.owed[x.Server] {
		return
	}
	if l := w.last[n]; l.kind == reqStop && l.waiter < st.waiter {
		w.fail("I27: the start of %s (w%d) failed on the Stop of %s (w%d), asked before it", x.Server, st.waiter, n, l.waiter)
	}
}

// checkDependencyDeadline is I24 for a start that failed: a failure for
// waiting too long names a prerequisite that was not ready for the
// whole DependencyWait.
func (w *world) checkDependencyDeadline(x loop.StartFailed) {
	if !strings.HasPrefix(x.Err, "dependency ") {
		return
	}
	n, _, _ := strings.Cut(strings.TrimPrefix(x.Err, "dependency "), " ")
	if p, _ := w.defOf(n); p.Task && w.autoDue[x.Server] && !w.owed[x.Server] && !w.startWaits(x.Server) && w.taskDone(n) && w.latest(n).settled && w.last[n].kind == reqNone &&
		w.failSeq[n] < w.latest(n).seq {
		w.fail("I24: the automatic restart of %s failed on %s, whose latest run exited 0 and is settled", x.Server, n)
	}
	if !strings.Contains(x.Err, "not ready after "+loop.DependencyWaitText) {
		return
	}
	if def, ok := w.defOf(x.Server); ok && !slices.Contains(w.chain(def), n) {
		w.fail("I24: %s failed for waiting too long for %s, which it no longer needs", x.Server, n)
	}
	now := max(w.now, w.firing)
	if at, ok := w.readyAt[n]; ok && now-at < loop.DependencyWait {
		w.fail("I24: %s failed for waiting too long for %s, which was ready %ds before", x.Server, n, (now-at)/loop.Second)
	}
}

// chain is every prerequisite of def, also through them.
func (w *world) chain(def loop.ServerDef) []string {
	var out []string
	var visit func(string)
	visit = func(n string) {
		if slices.Contains(out, n) || n == def.Name {
			return
		}
		if p, ok := w.defOf(n); ok {
			for _, x := range p.DependsOn {
				visit(x)
			}
		}
		out = append(out, n)
	}
	for _, n := range def.DependsOn {
		visit(n)
	}
	return out
}

// checkCurrent is L4: once quiet, every child of this daemon runs its
// record's current definition.
func (w *world) checkCurrent() {
	for _, id := range w.dirIDs() {
		d := w.dirs[id]
		if !d.alive || d.epoch != w.epoch {
			continue
		}
		def, ok := w.defOf(d.server)
		if !ok || def.Port != d.port || def.Digest != d.digest || d.gen != w.gen[d.server] {
			w.fail("L4: %s of %s runs a definition that changed or left", id, d.server)
		}
	}
}

// checkClosed is I3 and I11 once the daemon closed: Close answers every
// waiter, and the loop is closed only once every effect answered and
// handed back what it held.
func (w *world) checkClosed() {
	for id, wt := range w.waiters {
		if wt.epoch == w.epoch && wt.replies == 0 {
			w.fail("I3: waiter %d (%s %s) never answered", id, wt.kind, wt.server)
		}
	}
	for _, id := range w.dirIDs() {
		if w.dirs[id].daemonLock {
			w.fail("I11: the closed daemon still holds the lock of %s", id)
		}
	}
	for _, id := range w.connIDs() {
		if w.conns[id].held {
			w.fail("I11: the closed daemon still holds the socket %d of %s", id, w.conns[id].run)
		}
	}
}

// checkDeadlines is I16, checked whenever no timer is due: every timer
// that was due has been delivered, so every bound has had its chance.
func (w *world) checkDeadlines() {
	for id, wt := range w.waiters {
		if (wt.kind == "stop" || wt.kind == "dismiss") && w.waitsForSave(wt.server) {
			// Its runs are gone and its answer waits for the save of its
			// intent, which has no deadline of the Stop's.
			continue
		}
		if wt.epoch == w.epoch && wt.replies == 0 && wt.by != 0 && w.now >= wt.asked+wt.by {
			w.fail("I16: waiter %d (%s %s) unanswered %ds after it was asked", id, wt.kind, wt.server, (w.now-wt.asked)/loop.Second)
		}
	}
}

// waitsForSave says no child of server runs and a save is outstanding,
// or its result is held back.
func (w *world) waitsForSave(server string) bool {
	if slices.ContainsFunc(w.dirIDs(), func(id string) bool { d := w.dirs[id]; return d.server == server && d.alive }) {
		return false
	}
	return slices.ContainsFunc(w.outOrder, func(id loop.EffectID) bool { _, ok := w.out[id].(loop.Save); return ok }) ||
		slices.ContainsFunc(w.parkedOrder, func(id loop.EffectID) bool { _, ok := w.parked[id].event.(loop.Saved); return ok })
}

// checkStaged checks a directory the executor is asked to stage.
func (w *world) checkStaged(e loop.Stage) {
	y := e.Launch
	if w.closeAsked {
		w.fail("I9: %s after Close", describe(e))
	}
	if !w.diskWants(y.Name) {
		w.fail("I4: %s staged while the state file does not want %s", describe(e), y.Name)
	}
	w.checkStage(y)
	if w.owed[y.Name] {
		w.owed[y.Name], w.crashArmed[y.Name] = false, false
	}
	if w.crashArmed[y.Name] {
		w.crashArmed[y.Name] = false
		w.auto[y.Name]++
		if w.auto[y.Name] > loop.MaxRetries {
			w.fail("I13: %s is restarted a %d. time in a row", y.Name, w.auto[y.Name])
		}
	}
}
