package check

import (
	"fmt"
	"github.com/padmk/portside/internal/config"
	"maps"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/padmk/portside/internal/shim/core"
	"github.com/padmk/portside/internal/supervisor/loop"
	rv "github.com/padmk/portside/internal/supervisor/runview"
)

// The world is everything outside the loop: run directories and their
// shims, connections, the state file, hooks, and the user's requests. It
// shares no code with the loop but the types of its protocol.

type dirState uint8

const (
	staged    dirState = iota + 1 // .new-<id>, the daemon holds its lock
	published                     // shims/<id>
	gone                          // swept, discarded or removed
)

type endFact struct {
	code     int
	stopped  bool
	uptimeMs int64
	at       time.Time
}

type dir struct {
	id, server string
	port       int
	state      dirState
	// daemonLock: the daemon's copy of the lock is open.
	daemonLock bool
	// shim: the shim runs and holds the lock; child: F1, the child ran;
	// alive: the child runs.
	shim, child, alive bool
	// stubborn is how many signals the child survives; SIGKILL always
	// ends it.
	stubborn int
	end      *endFact
	settled  bool
	lastSig  uint64
	lastKind core.Sig
	// sigs are the signals the shim executed, in order.
	sigs []core.Sig
	// epoch is the daemon that launched the shim; boot the boot id its
	// spec.json records. rebooted: a reboot ended it with no end.json.
	epoch    int
	boot     int
	rebooted bool
	// seq orders the dirs by their staging; gen is the generation of
	// the server's name then, digest its launch definition's. record is
	// the generation of the record it belongs to: gen, or the current one
	// for a run a later daemon's inventory found.
	seq int
	// rid is the record id the directory's spec names; unreadable: its
	// spec.json cannot be read (the inventory decodes what it can of it).
	rid        string
	unreadable bool
	gen        int
	record     int
	digest     string
	task       bool
	// exempt: a restart, reload, watch or memory stop may signal it;
	// memory: a memory stop was asked, so on_crash may fire for it.
	exempt, memory bool
	// discarded: the loop or the sweep gave the dir up before its shim
	// launched, or a later daemon found it published with no shim
	// launched, which ends no run of its record (C1, NeverRan).
	discarded bool
	// told: the last readiness check reported to the loop was ready;
	// ever that one ever was; readyFile is F2; recovers counts
	// on_recover.
	told, ever, readyFile bool
	recovers              int
}

type conn struct {
	id   uint64
	run  string
	open bool
	// held: the daemon's socket is open (from its dial until its
	// CloseConn or the daemon's end).
	held   bool
	frames []rv.Event
	// running: the last status the daemon read on it showed the child
	// running.
	running bool
}

type reqKind uint8

const (
	reqNone reqKind = iota
	reqStart
	reqStop
)

type lastReq struct {
	kind   reqKind
	waiter loop.WaiterID
}

type waiter struct {
	// prev is the server's last request before this one, which counts
	// again when this one is refused.
	prev    lastReq
	epoch   int
	kind    string
	server  string
	replies int
	outcome loop.Outcome
	// asked is when it was asked; by is how long the loop may take to
	// answer it, 0 for no bound of its own.
	asked, by loop.Duration
	// gen is the generation of its server's record when it was asked.
	gen int
	// copyShown says the loop showed the copy when it was asked.
	copyShown bool
	// admitted says the step that took the request has ended.
	admitted bool
}

// Save variants: the write works, fails before its rename (the old file
// stays) or after it (the new file is visible, the answer is an error).
const (
	saveOK = iota
	saveFailBefore
	saveFailAfter
)

type world struct {
	rng     *rand.Rand
	defs    []loop.ServerDef
	restore bool
	// gen counts, per name, how often the loop's record of it went;
	// names are the records the loop showed last, hasCopy says the copy
	// is one of them.
	gen     map[string]int
	names   map[string]bool
	hasCopy bool
	nextSeq int
	// barrier holds, per target of a Restart, the runs that must be
	// gone before its next run; copyBoot the boot of the copy's last
	// start request.
	barrier map[string][]string
	// lineage holds, per name a reload added, the runs of dropped
	// records that were not gone then: the name's first run waits for
	// them (D52).
	lineage map[string][]string
	// copyAdded is the boot under which the copy was last added.
	copyAdded int
	// copyAsked is the boot under which the copy was last added or
	// started: the loop saves it before it answers.
	copyAsked int
	// originDropped is the last reload that dropped the copy's origin,
	// and with it the copy.
	originDropped loop.WaiterID
	// restored are the names the state file wanted when this daemon
	// started.
	restored map[string]bool
	// failSeq is, per name, the staging count when a start of it last
	// failed.
	failSeq map[string]int
	// readyAt is when each name was last ready as a prerequisite;
	// firing is the due time of the timer being applied, 0 for none.
	readyAt    map[string]loop.Duration
	firing     loop.Duration
	copyBoot   int
	copyDigest string

	dirs     map[string]*dir
	conns    map[uint64]*conn
	nextConn uint64
	disk     *loop.Image
	hooks    map[string]int
	last     map[string]lastReq
	// budget follows each server's automatic restarts (I13): armed after
	// a crash, auto the restarts since the user's last request.
	crashArmed map[string]bool
	auto       map[string]int
	// owed: a start the user asked for is not staged or answered yet;
	// the run it stages is the user's, not an automatic restart, also
	// when a crash came between (of the daemon or of the old run).
	owed map[string]bool
	// askedIn is, per name, the last epoch that asked for its start or
	// the start of a server that needs it.
	askedIn map[string]int
	// autoIn is, per name, the epoch its child last ended with a restart
	// due.
	autoIn map[string]int
	// autoDue: the server's next run is an automatic restart, which
	// needs only its direct tasks.
	autoDue map[string]bool

	st    *loop.State
	epoch int
	// bootID changes with every reboot.
	bootID   int
	out      map[loop.EffectID]loop.Effect
	outOrder []loop.EffectID
	// parked are results of effects carried out and not delivered yet;
	// they are delivered in any order, or lost with the daemon.
	parked      map[loop.EffectID]parkedResult
	parkedOrder []loop.EffectID
	// now is the fake monotonic clock; due the time each timer is due.
	// The executor delivers a due timer before any other input.
	now        loop.Duration
	due        map[loop.EffectID]loop.Duration
	waiters    map[loop.WaiterID]*waiter
	nextWaiter loop.WaiterID
	shutAll    bool
	shutAsked  bool
	closeAsked bool
	// live: the walk's liveness checks ran. calm: children end on the
	// first signal.
	live, calm bool
	// misc holds the exits of launched shims, which the daemon learns
	// from waiting for its child.
	misc []rv.Event

	trace []string
	bad   string
}

// A stage that failed still holds its port until its answer arrives.
type parkedResult struct {
	effect loop.Effect
	event  loop.Event
}

func newWorld(seed uint64, defs []loop.ServerDef) *world {
	w := &world{
		rng:        rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)),
		defs:       defs,
		restore:    true,
		dirs:       map[string]*dir{},
		conns:      map[uint64]*conn{},
		hooks:      map[string]int{},
		last:       map[string]lastReq{},
		crashArmed: map[string]bool{},
		autoDue:    map[string]bool{},
		owed:       map[string]bool{},
		askedIn:    map[string]int{},
		autoIn:     map[string]int{},
		auto:       map[string]int{},
		waiters:    map[loop.WaiterID]*waiter{},
		bootID:     1,
		gen:        map[string]int{},
		names:      map[string]bool{},
		barrier:    map[string][]string{},
		lineage:    map[string][]string{},
		readyAt:    map[string]loop.Duration{},
		failSeq:    map[string]int{},
	}
	w.boot()
	return w
}

// recordOf is the id of the record name resolves to now, else of a removed
// record of that name that still holds a run (what a Stop names), "" for
// none.
func (w *world) recordOf(name string) loop.RecordID {
	var removed loop.RecordID
	for _, v := range w.st.Views() {
		switch {
		case v.Name == name && !v.Dropped:
			return v.ID
		case v.Name == name && v.Run != "":
			removed = v.ID
		}
	}
	return removed
}

// namesOf are the names of the records img wants running.
func namesOf(img loop.Image) []string {
	var out []string
	for _, id := range img.Wanted {
		for _, e := range img.Servers {
			if e.ID == id {
				out = append(out, e.Name)
			}
		}
	}
	return out
}

func (w *world) log(format string, args ...any) {
	w.trace = append(w.trace, fmt.Sprintf(format, args...))
}

func (w *world) fail(format string, args ...any) {
	if w.bad == "" {
		w.bad = fmt.Sprintf(format, args...)
		w.log("VIOLATION %s", w.bad)
	}
}

// boot starts a daemon: sweep, inventory, state file, New.
func (w *world) boot() {
	w.epoch++
	w.shutAll, w.shutAsked, w.closeAsked = false, false, false
	w.out, w.outOrder, w.misc = map[loop.EffectID]loop.Effect{}, nil, nil
	w.parked, w.parkedOrder, w.due = map[loop.EffectID]parkedResult{}, nil, map[loop.EffectID]loop.Duration{}
	var found []rv.Found
	for _, id := range w.dirIDs() {
		d := w.dirs[id]
		switch {
		case d.state == staged:
			d.state, d.discarded = gone, true // swept before its shim launched
		case d.state == published && d.settled:
			d.state = gone
		case d.state == published:
			// Its shim never launched: the loop applies it as a run that
			// never ran, which leaves its record's history as it was.
			d.discarded = d.discarded || d.epoch == 0
			if d.unreadable {
				// The inventory decodes what it can of a rejected spec.
				found = append(found, rv.Found{ID: id, Server: d.server, Port: d.port, Record: d.rid, SpecOK: false})
				continue
			}
			found = append(found, rv.Found{ID: id, Server: d.server, Port: d.port, Record: d.rid, SpecOK: true, Task: d.task})
		}
	}
	var img *loop.Image
	w.restored = map[string]bool{}
	if w.disk != nil {
		c := cloneImage(*w.disk)
		img = &c
		for _, n := range namesOf(c) {
			w.restored[n] = true
		}
	}
	for _, d := range w.dirs {
		d.told = false // the new daemon heard no check yet
	}
	w.log("boot epoch %d found %d", w.epoch, len(found))
	w.barrier, w.lineage = map[string][]string{}, map[string][]string{}
	st, o := loop.New(loop.Config{Servers: w.defs, Restore: w.restore, Epoch: "e" + strconv.Itoa(w.epoch),
		Boot: "b" + strconv.Itoa(w.bootID)}, img, found)
	w.st = st
	w.syncNames()
	// A run the inventory found belongs to the record its name has now.
	for _, f := range found {
		if w.names[f.Server] {
			w.dirs[f.ID].record = w.gen[f.Server]
		}
	}
	w.absorb(o)
	w.checkState()
}

// syncNames follows the loop's records: a name whose record went
// starts a new generation.
func (w *world) syncNames() {
	now := map[string]bool{}
	for _, v := range w.st.Views() {
		if !v.Dropped {
			now[v.Name] = true
		}
	}
	for n := range w.names {
		if !now[n] {
			w.gen[n]++
			delete(w.barrier, n)
			delete(w.lineage, n)
			for _, d := range w.dirs {
				if d.server == n {
					d.exempt = true // its record went: the loop stops it
				}
			}
		}
	}
	w.names, w.hasCopy = now, now[copyDef.Name]
}

// added records the lineage of every name a reload added: the dirs of
// dropped records not gone yet.
func (w *world) added(before map[string]bool) {
	var held []string
	for _, id := range w.dirIDs() {
		if d := w.dirs[id]; d.state != gone && d.record != w.gen[d.server] {
			held = append(held, id)
		}
	}
	for n := range w.names {
		if !before[n] {
			w.lineage[n] = held
		}
	}
}

// defOf is the current definition of a name the loop holds.
func (w *world) defOf(name string) (loop.ServerDef, bool) {
	if name == copyDef.Name {
		c := copyDef
		c.Digest = w.copyDigest
		return c, w.hasCopy
	}
	for _, d := range w.defs {
		if d.Name == name {
			return d, true
		}
	}
	return loop.ServerDef{}, false
}

func (w *world) dirIDs() []string {
	ids := make([]string, 0, len(w.dirs))
	for id := range w.dirs {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

func cloneImage(img loop.Image) loop.Image {
	return loop.Image{Wanted: slices.Clone(img.Wanted), Servers: slices.Clone(img.Servers), Applied: slices.Clone(img.Applied),
		Copies: slices.Clone(img.Copies), Boot: img.Boot}
}

// step delivers one event to the loop.
func (w *world) step(ev loop.Event) { w.stepOut(ev) }

// checkEpoch is the wall time of the fake clock's start; the host's time of
// an event is checkEpoch plus the fake monotonic time.
var checkEpoch = time.Date(2026, time.December, 5, 0, 0, 0, 0, time.UTC).UnixNano()

// wallNow is the host's time the checker stamps its events with.
func (w *world) wallNow() int64 { return checkEpoch + int64(w.now) }

// stepOut is step, which returns what the loop applied.
func (w *world) stepOut(ev loop.Event) loop.Out {
	before := w.names
	o := w.st.Step(loop.Envelope{At: w.wallNow(), Ev: ev})
	w.syncNames()
	if _, ok := ev.(loop.Reload); ok {
		w.added(before)
	}
	w.absorb(o)
	w.checkState()
	return o
}

// absorb records what a step returned and checks what it emitted.
func (w *world) absorb(o loop.Out) {
	for _, e := range o.Effects {
		id := e.EffectID()
		w.out[id] = e
		w.outOrder = append(w.outOrder, id)
		if a, ok := e.(loop.Arm); ok {
			w.due[id] = w.now + a.After
		}
		w.onEmit(e)
	}
	for _, r := range o.Replies {
		w.onReply(r)
	}
}

func (w *world) remove(id loop.EffectID) loop.Effect {
	e := w.out[id]
	delete(w.out, id)
	delete(w.due, id)
	w.outOrder = slices.DeleteFunc(w.outOrder, func(x loop.EffectID) bool { return x == id })
	return e
}

// park carries out an outstanding effect and keeps its result back.
func (w *world) park(id loop.EffectID, variant int) {
	e := w.remove(id)
	w.log("carry out %s variant %d", describe(e), variant)
	if res := w.exec(e, variant); res != nil {
		w.parked[id] = parkedResult{e, res}
		w.parkedOrder = append(w.parkedOrder, id)
	}
}

// deliverParked delivers the parked result of effect id.
func (w *world) deliverParked(id loop.EffectID) {
	res := w.parked[id].event
	delete(w.parked, id)
	w.parkedOrder = slices.DeleteFunc(w.parkedOrder, func(x loop.EffectID) bool { return x == id })
	w.log("deliver the result of #%d", id)
	w.step(res)
}

// request sends a request with a new waiter.
func (w *world) request(kind, server string) loop.WaiterID {
	w.nextWaiter++
	id := w.nextWaiter
	wt := &waiter{epoch: w.epoch, kind: kind, server: server, prev: w.last[server], asked: w.now, gen: w.gen[server], copyShown: w.hasCopy}
	w.waiters[id] = wt
	switch kind {
	case "stop", "dismiss":
		for _, d := range w.dirs {
			if d.server == server && d.state == published && d.alive {
				wt.by = ladderWait
			}
		}
	case "shutdown", "shutdown-all":
		wt.by = ladderWait + loop.ShutdownMargin
	case "close":
		wt.by = loop.CloseWait
	}
	w.log("request %s %s (w%d)", kind, server, id)
	var ev loop.Event
	// targets are the servers the request names with each one's waiter, and
	// before the world's model of the request's servers before it: a target
	// the guard answers busy gets it back.
	var targets []string
	ids := map[string]loop.WaiterID{}
	before := w.modelOf()
	switch kind {
	case "start", "start-ready", "schedule", "restart", "restart-ready", "start-together":
		targets = strings.Split(server, "+")
		for i, t := range targets {
			ids[t] = id
			if i > 0 {
				// Each further target has a waiter of its own, so a busy
				// answer to it is seen.
				w.nextWaiter++
				ids[t] = w.nextWaiter
				k := kind
				if k == "restart-ready" {
					k = "restart"
				}
				w.waiters[ids[t]] = &waiter{epoch: w.epoch, kind: k, server: t, prev: w.last[t], asked: w.now, gen: w.gen[t]}
			}
			if _, ok := w.defOf(t); i > 0 && !ok {
				continue // the loop answers it Unknown
			}
			if t == copyDef.Name {
				w.copyAsked = w.bootID // a start claims a copy an earlier boot left
			}
			w.askedIn[t] = w.epoch
			if def, ok := w.defOf(t); ok {
				for _, n := range w.chain(def) {
					w.askedIn[n] = w.epoch
				}
			}
			w.last[t] = lastReq{kind: reqStart, waiter: ids[t]}
			w.crashArmed[t], w.auto[t], w.autoDue[t], w.owed[t] = false, 0, false, true
			if t == copyDef.Name {
				w.copyBoot = w.bootID
			}
		}
		switch kind {
		case "restart", "restart-ready", "start-together":
			wt.server = targets[0]
			group := make([]loop.Target, len(targets))
			for i, t := range targets {
				group[i] = loop.Target{Name: t, Record: w.recordOf(t), Waiter: ids[t]}
			}
			switch kind {
			case "restart":
				ev = loop.Restart{Targets: group}
			case "restart-ready":
				// Checked as a start until ready (I14).
				wt.kind = "start-ready"
				group[0].UntilReady = true
				ev = loop.Restart{Targets: group}
			default:
				for _, t := range targets {
					w.waiters[ids[t]].kind = "start"
				}
				ev = loop.StartTogether{Targets: group}
			}
		case "schedule":
			ev = loop.Start{Name: server, Record: w.recordOf(server), Waiter: id, Trigger: loop.TriggerSchedule}
		default:
			ev = loop.Start{Name: server, Record: w.recordOf(server), Waiter: id, UntilReady: kind == "start-ready"}
		}
	case "stop", "dismiss":
		targets, ids[server] = []string{server}, id
		w.last[server] = lastReq{kind: reqStop, waiter: id}
		w.crashArmed[server], w.auto[server], w.autoDue[server], w.owed[server] = false, 0, false, false
		delete(w.barrier, server)
		ev = loop.Stop{Name: server, Record: w.recordOf(server), Waiter: id, Dismiss: kind == "dismiss"}
	case "addcopy":
		w.copyDigest, w.copyAsked = "", w.bootID
		ev = loop.AddCopy{Origin: "a", Def: copyDef, Definition: copyDefinition, Waiter: id}
	case "reload":
		targets, ids[renamed.Name] = []string{renamed.Name}, id
		ev = w.reload(id)
	case "shutdown", "shutdown-all":
		w.shutAsked = true
		w.shutAll = w.shutAll || kind == "shutdown-all"
		ev = loop.Shutdown{Waiter: id, All: kind == "shutdown-all"}
	case "close":
		w.closeAsked = true
		ev = loop.Close{Waiter: id}
	}
	var runs map[string][]string
	if x, ok := ev.(loop.Restart); ok {
		runs = w.restartTargets(x)
	}
	offered := map[string]loop.View{}
	for _, t := range targets {
		if v, ok := w.viewOf(w.recordOf(t)); ok {
			offered[t] = v
		}
	}
	w.step(ev)
	wt.admitted = true
	for _, t := range ids {
		w.waiters[t].admitted = true
	}
	busy := map[string]bool{}
	for _, t := range targets {
		o := w.waiters[ids[t]].outcome
		if o.Kind == loop.Busy || kind == "reload" && o.Err == loop.ErrBusy {
			busy[t] = true
			w.restoreModel(before, t)
		}
	}
	for t, v := range offered {
		w.checkOffered(kind, t, v, busy[t])
	}
	for _, t := range targets {
		// An admitted target asks for its prerequisites, also one that
		// was answered busy itself.
		if def, ok := w.defOf(t); ok && !busy[t] && w.askedIn[t] == w.epoch {
			for _, n := range w.chain(def) {
				w.askedIn[n] = w.epoch
			}
		}
	}
	if runs != nil {
		w.barriers(runs, busy)
	}
	if kind == "schedule" && wt.replies == 1 && wt.outcome.Kind == loop.OK && w.last[server].waiter == id {
		// Answered at once: the server was active, and the schedule
		// skipped it.
		w.last[server] = wt.prev
	}
	return id
}

// viewOf is the view of the record with id, also a removed one.
func (w *world) viewOf(id loop.RecordID) (loop.View, bool) {
	for _, v := range w.st.Views() {
		if id != "" && v.ID == id {
			return v, true
		}
	}
	return loop.View{}, false
}

// checkOffered checks I31 for a request of kind on target t, whose view
// before the request was v and which the guard answered busy or not: a
// request the view offers is not busy, and a Restart of a running server
// the view offers none is busy.
func (w *world) checkOffered(kind, t string, v loop.View, busy bool) {
	switch kind {
	case "start", "start-ready", "start-together":
		if v.CanStart && busy {
			w.fail("I31: a Start of %s that its view offered was answered busy", t)
		}
	case "stop", "dismiss":
		if v.CanStop && busy {
			w.fail("I31: a Stop of %s that its view offered was answered busy", t)
		}
	case "restart", "restart-ready":
		switch {
		case v.CanRestart && busy:
			w.fail("I31: a Restart of %s that its view offered was answered busy", t)
		case !v.CanRestart && !busy && !v.Dropped && v.Status == loop.Running:
			w.fail("I31: a Restart of running %s that its view did not offer was taken", t)
		}
	}
}

// restartTargets lets the restart signal the targets' runs and returns
// them per target: each run of its name left.
func (w *world) restartTargets(x loop.Restart) map[string][]string {
	runs := map[string][]string{}
	for _, tg := range x.Targets {
		if _, ok := w.defOf(tg.Name); !ok || runs[tg.Name] != nil {
			continue
		}
		runs[tg.Name] = []string{}
		for _, id := range w.dirIDs() {
			if d := w.dirs[id]; d.server == tg.Name && d.state != gone {
				d.exempt = true
				runs[tg.Name] = append(runs[tg.Name], id)
			}
		}
	}
	return runs
}

// barriers holds the next run of each target of a Restart the guard
// admitted until every run the admitted targets had is gone.
func (w *world) barriers(runs map[string][]string, busy map[string]bool) {
	var all []string
	for _, n := range slices.Sorted(maps.Keys(runs)) {
		if !busy[n] {
			all = append(all, runs[n]...)
		}
	}
	for n := range runs {
		if !busy[n] {
			w.barrier[n] = slices.Clone(all)
		}
	}
}

// model is the world's model of the servers' requests, which a request
// the guard answers busy leaves as it was.
type model struct {
	last                      map[string]lastReq
	crashArmed, autoDue, owed map[string]bool
	auto, askedIn             map[string]int
	barrier                   map[string][]string
	exempt                    map[string]bool
	copyAsked, copyBoot       int
}

// modelOf is a copy of the world's model.
func (w *world) modelOf() model {
	m := model{last: maps.Clone(w.last), crashArmed: maps.Clone(w.crashArmed), autoDue: maps.Clone(w.autoDue), owed: maps.Clone(w.owed),
		auto: maps.Clone(w.auto), askedIn: maps.Clone(w.askedIn), barrier: maps.Clone(w.barrier), exempt: map[string]bool{},
		copyAsked: w.copyAsked, copyBoot: w.copyBoot}
	for id, d := range w.dirs {
		m.exempt[id] = d.exempt
	}
	return m
}

// restoreModel gives server t its model from before a request the guard
// answered busy.
func (w *world) restoreModel(m model, t string) {
	w.last[t] = m.last[t]
	w.crashArmed[t], w.autoDue[t], w.owed[t], w.auto[t] = m.crashArmed[t], m.autoDue[t], m.owed[t], m.auto[t]
	w.askedIn[t] = m.askedIn[t]
	w.barrier[t] = m.barrier[t]
	if t == copyDef.Name {
		w.copyAsked, w.copyBoot = m.copyAsked, m.copyBoot
	}
	for id, d := range w.dirs {
		if d.server == t {
			d.exempt = m.exempt[id]
		}
	}
}

// copyDef is the temporary copy the world adds, of a.
var copyDef = loop.ServerDef{Name: "a-wt", Port: 4, Restart: loop.RestartOnFailure, Enabled: true}

// variants are the configurations a reload picks from: the base, b's
// launch changed, c removed with d no longer needing b, and a removed.
func variants() [][]loop.ServerDef {
	base := func() []loop.ServerDef {
		out := slices.Clone(defs)
		for i := range out {
			out[i].DependsOn = slices.Clone(out[i].DependsOn)
		}
		return out
	}
	v1 := base()
	v1[1].Digest = "2"
	v2 := slices.DeleteFunc(base(), func(d loop.ServerDef) bool { return d.Name == "c" })
	for i := range v2 {
		if v2[i].Name == "d" {
			v2[i].DependsOn = []string{"t"}
		}
	}
	v3 := slices.DeleteFunc(base(), func(d loop.ServerDef) bool { return d.Name == "a" })
	v4 := base()
	for i := range v4 {
		if v4[i].Name == "c" {
			v4[i] = renamed
		}
	}
	return [][]loop.ServerDef{base(), v1, v2, v3, v4}
}

// renamed is c renamed, with no port: only the lineage of the dropped c
// holds its start back, and it runs beside the portless task t.
var renamed = loop.ServerDef{Name: "e", Enabled: true}

// reload picks a configuration; a rename of c may carry c's intent over
// to the name it adds.
func (w *world) reload(id loop.WaiterID) loop.Event {
	vs := variants()
	next := vs[w.rng.IntN(len(vs))]
	rename := loop.Rename{}
	if !w.names[renamed.Name] && slices.ContainsFunc(next, func(d loop.ServerDef) bool { return d.Name == renamed.Name }) && w.rng.IntN(2) == 0 {
		rename = w.rename("c", renamed.Name)
		if w.renameDue(rename) {
			w.last[rename.To] = lastReq{kind: reqStart}
			w.crashArmed[rename.To], w.auto[rename.To], w.autoDue[rename.To], w.owed[rename.To] = false, 0, false, true
		}
	}
	return w.reloadTo(id, next, rename, "")
}

// rename is the rename of the record from resolves to now to the name to.
func (w *world) rename(from, to string) loop.Rename {
	return loop.Rename{From: w.recordOf(from), To: to}
}

// renameDue says a reload applied now starts the renamed server: the
// record it renames is configured, current and wanted.
func (w *world) renameDue(rn loop.Rename) bool {
	for _, v := range w.st.Views() {
		if rn.From != "" && v.ID == rn.From && !v.Dropped && v.Origin == "" {
			return v.Wanted
		}
	}
	return false
}

// reloadTo moves to the configuration next, carrying rename over and
// giving the copy the launch digest copyDigest; a run whose definition
// changed or left may be signalled.
func (w *world) reloadTo(id loop.WaiterID, next []loop.ServerDef, rename loop.Rename, copyDigest string) loop.Event {
	ev := loop.Reload{Servers: next, Global: &config.Config{}, Rename: rename, Waiter: id}
	if w.renameDue(rename) {
		w.askedIn[rename.To] = w.epoch
	}
	if copyDigest != w.copyDigest {
		w.copyDigest = copyDigest
		ev.CopyDigests = map[string]string{copyDef.Name: copyDigest}
		for _, d := range w.dirs {
			if d.server == copyDef.Name {
				d.exempt = true
			}
		}
	}
	for _, did := range w.dirIDs() {
		d := w.dirs[did]
		i := slices.IndexFunc(next, func(x loop.ServerDef) bool { return x.Name == d.server })
		if d.server == copyDef.Name {
			i = slices.IndexFunc(next, func(x loop.ServerDef) bool { return x.Name == "a" })
			if i >= 0 {
				continue
			}
		}
		if i < 0 || d.server != copyDef.Name && (next[i].Port != d.port || next[i].Digest != d.digest) {
			d.exempt = true
		}
	}
	if !slices.ContainsFunc(next, func(d loop.ServerDef) bool { return d.Name == "a" }) {
		w.originDropped = id
	}
	w.defs = next
	w.log("reload to %v", names(next))
	return ev
}

func names(ds []loop.ServerDef) []string {
	var out []string
	for _, d := range ds {
		out = append(out, d.Name)
	}
	return out
}

// answer carries out an outstanding effect and delivers its result.
func (w *world) answer(id loop.EffectID, variant int) {
	due := w.due[id]
	e := w.remove(id)
	w.log("answer %s variant %d", describe(e), variant)
	if res := w.exec(e, variant); res != nil {
		// A timer that fires early is the loop's now while it applies.
		w.firing = due
		w.step(res)
		w.firing = 0
	}
}

// exec carries out an effect in the world and returns its result.
func (w *world) exec(e loop.Effect, variant int) loop.Event {
	switch x := e.(type) {
	case loop.Arm:
		return loop.Fired{ID: x.ID}
	case loop.Save:
		img := cloneImage(x.Image)
		switch variant {
		case saveFailBefore:
			return loop.Saved{ID: x.ID, Err: "write failed"}
		case saveFailAfter:
			w.writeDisk(img)
			return loop.Saved{ID: x.ID, Err: "sync failed"}
		}
		w.writeDisk(img)
		return loop.Saved{ID: x.ID}
	case loop.WriteSignal:
		w.signal(x)
		return loop.RunResult{ID: x.ID}
	case loop.CloseConn:
		if c := w.conns[x.Conn]; c != nil {
			c.open, c.held, c.frames = false, false, nil
		}
		return loop.RunResult{ID: x.ID}
	case loop.Discard:
		w.releaseLock(x.Run, "Discard")
		if d := w.dirs[x.Run]; d != nil && d.state == staged {
			d.state, d.discarded = gone, true
		}
		return loop.RunResult{ID: x.ID}
	case loop.Retire:
		w.releaseLock(x.Run, "Retire")
		if variant != 0 {
			return loop.Retired{ID: x.ID, Err: "the rename failed"}
		}
		if d := w.dirs[x.Run]; d != nil {
			d.state = gone
			d.discarded = d.discarded || d.epoch == 0 // its shim never launched
		}
		return loop.Retired{ID: x.ID}
	case loop.StartFailed:
		return loop.RunResult{ID: x.ID}
	case loop.Log:
		return loop.RunResult{ID: x.ID}
	case loop.Stage:
		l := x.Launch
		if variant != 0 {
			return loop.Staged{ID: x.ID, Run: x.Run, Fail: &loop.StageFailure{Text: "could not stage the run directory"}}
		}
		def, _ := w.defOf(l.Name)
		w.nextSeq++
		w.dirs[x.Run] = &dir{id: x.Run, server: l.Name, port: l.Port, rid: string(l.Record), state: staged, daemonLock: true,
			seq: w.nextSeq, gen: w.gen[l.Name], record: w.gen[l.Name], digest: def.Digest, task: def.Task}
		return loop.Staged{ID: x.ID, Run: x.Run}
	case loop.Publish:
		d := w.dirs[x.Run]
		if d == nil || !d.daemonLock {
			w.fail("I10: Publish of %s with its lock released", x.Run)
		} else if variant == 0 {
			d.state = published
			return loop.Published{ID: x.ID, Run: x.Run, OK: true}
		}
		return loop.Published{ID: x.ID, Run: x.Run}
	case loop.Fork:
		d := w.dirs[x.Run]
		if d == nil || !d.daemonLock || d.state != published {
			w.fail("I10: Fork of %s with its lock released or unpublished", x.Run)
			return loop.Forked{ID: x.ID, Run: x.Run}
		}
		d.daemonLock = false
		if variant != 0 {
			return loop.Forked{ID: x.ID, Run: x.Run}
		}
		d.shim, d.child, d.alive, d.epoch, d.boot = true, true, true, w.epoch, w.bootID
		if !w.calm {
			d.stubborn = w.rng.IntN(3)
		}
		return loop.Forked{ID: x.ID, Run: x.Run, OK: true}
	case loop.RunEffect:
		return loop.RunResult{ID: x.ID, Ev: w.runEffect(x.E, variant)}
	}
	w.fail("unknown effect %T", e)
	return nil
}

// releaseLock closes the daemon's lock of run; no effect may still use it.
func (w *world) releaseLock(run, by string) {
	for _, e := range w.out {
		if publishOf(run)(e) || forkOf(run)(e) {
			w.fail("I10: %s closed the lock of %s while %s uses it", by, run, describe(e))
		}
	}
	if d := w.dirs[run]; d != nil {
		d.daemonLock = false
	}
}

func (w *world) runEffect(e rv.Effect, variant int) rv.Event {
	run := rv.RunOf(e)
	d := w.dirs[run]
	switch x := e.(type) {
	case rv.ProbeRun:
		return rv.Probed{Try: x.Try, Inputs: w.inputs(d)}
	case rv.Dial:
		if d == nil || !d.shim {
			return rv.Dialed{Try: x.Try}
		}
		w.nextConn++
		c := &conn{id: w.nextConn, run: run, open: true, held: true}
		c.frames = append(c.frames, rv.StatusFrame{On: rv.On{Lane: x.Lane, Conn: c.id}, Status: status(d)})
		w.conns[c.id] = c
		return rv.Dialed{Try: x.Try, Conn: c.id}
	case rv.ReadLog:
		return rv.LogRead(x)
	case rv.CreateSettled:
		if variant != 0 {
			return rv.SettledCreated{Lane: x.Lane}
		}
		if d != nil {
			d.settled = true
		}
		w.checkState()
		return rv.SettledCreated{Lane: x.Lane, OK: true}
	case rv.FireEffects:
		if x.Crash {
			w.hooks[run]++
			if w.hooks[run] > 1 {
				w.fail("I7: on_crash of %s fired %d times", run, w.hooks[run])
			}
			if d == nil || !crashed(d) && !d.memory && !w.gaveUp(d) {
				w.fail("I7: on_crash of %s, which did not crash", run)
			}
		}
		return rv.Fired{Lane: x.Lane}
	case rv.Remove:
		if d != nil {
			d.state = gone
		}
		return nil
	case rv.CreateReady:
		if d == nil || d.readyFile {
			return rv.ReadyCreated{Lane: x.Lane}
		}
		d.readyFile = true
		return rv.ReadyCreated{Lane: x.Lane, OK: true}
	case rv.FireRecover:
		if d == nil || !d.ever {
			w.fail("I17: on_recover of %s, which no check reported ready", run)
		}
		if d != nil {
			d.recovers++
			if d.recovers > 1 {
				w.fail("I17: on_recover of %s fired %d times", run, d.recovers)
			}
		}
		return nil
	}
	w.fail("unknown run effect %T", e)
	return nil
}

func (w *world) inputs(d *dir) rv.Inputs {
	if d == nil || d.state == gone {
		return rv.Inputs{Lock: rv.LockFree}
	}
	in := rv.Inputs{Lock: rv.LockFree, FilesOK: !d.unreadable, Child: d.child, Settled: d.settled,
		BootSpec: strconv.Itoa(d.boot), BootNow: strconv.Itoa(w.bootID), Members: rv.MembersNone}
	if d.shim || d.daemonLock {
		in.Lock = rv.LockHeld
	}
	if d.end != nil {
		in.End, in.EndCode, in.EndStopped, in.EndUptimeMs, in.EndAt = true, d.end.code, d.end.stopped, d.end.uptimeMs, d.end.at.UnixNano()
	}
	in.Ready = d.readyFile
	return in
}

func status(d *dir) core.Status {
	st := core.Status{Proto: core.Proto, ID: d.id, Phase: core.Running, LastSig: d.lastSig, LastKind: d.lastKind}
	if d.end != nil {
		st.Phase, st.HasExit, st.Exit = core.Exited, true, core.Exit{Code: d.end.code}
	}
	return st
}

// gaveUp says d may be the last run of a round that always restarts:
// its exit 0 counts as a crash once the budget is spent.
func (w *world) gaveUp(d *dir) bool {
	def, _ := w.defOf(d.server)
	return def.Restart == loop.RestartAlways && d.end != nil && !d.end.stopped
}

func crashed(d *dir) bool { return d.end != nil && !d.end.stopped && d.end.code != 0 }

// signal is the shim's handling of a signal request.
func (w *world) signal(x loop.WriteSignal) {
	c := w.conns[x.Conn]
	d := w.dirs[x.Run]
	if c == nil || !c.open || d == nil || !d.shim {
		return
	}
	res := core.Refused
	kill := false
	if x.N > d.lastSig {
		if x.Sig <= d.lastKind {
			w.fail("I15: %s executes signal %d after %d", x.Run, x.Sig, d.lastKind)
		}
		d.lastSig, d.lastKind = x.N, x.Sig
		d.sigs = append(d.sigs, x.Sig)
		res = core.Empty
		if d.alive {
			res = core.Delivered
			if x.Sig == core.SigKill || d.stubborn == 0 {
				kill = true
			} else {
				d.stubborn--
			}
		}
	}
	c.frames = append(c.frames, rv.AckFrame{On: rv.On{Lane: rv.Lane{Run: x.Run}, Conn: c.id}, N: x.N, Result: res})
	if kill {
		w.childEnds(d, 130, 1000)
	}
}

// check reports a readiness check of d's child to the loop.
func (w *world) check(d *dir, ready bool) {
	d.told = ready
	d.ever = d.ever || ready
	w.log("readiness of %s: %v", d.id, ready)
	reason := ""
	if !ready {
		reason = "port closed"
	}
	w.step(loop.Readiness{Run: d.id, Ready: ready, Reason: reason})
}

// childEnds is the child's exit: the shim writes end.json, pushes its
// status, closes its connections and exits.
func (w *world) childEnds(d *dir, code int, uptimeMs int64) {
	d.alive = false
	d.end = &endFact{code: code, stopped: d.lastSig > 0, uptimeMs: uptimeMs,
		at: time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC).Add(time.Duration(uptimeMs) * time.Millisecond)}
	if def, ok := w.defOf(d.server); ok && !d.end.stopped &&
		(crashed(d) && def.Restart != loop.RestartNo || code == 0 && def.Restart == loop.RestartAlways) {
		w.autoDue[d.server] = true
		w.autoIn[d.server] = w.epoch
	}
	if !d.end.stopped && loop.Duration(uptimeMs)*loop.Millisecond > loop.LongRun {
		w.auto[d.server] = 0 // a long run, also one that exited 0, starts a new round
	}
	if crashed(d) {
		w.crashArmed[d.server] = true
	}
	d.shim = false
	for _, id := range w.connIDs() {
		c := w.conns[id]
		if c.run == d.id && c.open {
			on := rv.On{Lane: rv.Lane{Run: d.id}, Conn: c.id}
			c.frames = append(c.frames, rv.StatusFrame{On: on, Status: status(d)}, rv.EOF{On: on})
		}
	}
	if d.epoch == w.epoch {
		w.misc = append(w.misc, rv.ChildExited{Lane: rv.Lane{Run: d.id}})
	}
}

func (w *world) connIDs() []uint64 {
	ids := make([]uint64, 0, len(w.conns))
	for id := range w.conns {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// deliver hands the loop the next frame of connection id.
func (w *world) deliver(id uint64) {
	c := w.conns[id]
	ev := c.frames[0]
	c.frames = c.frames[1:]
	if _, eof := ev.(rv.EOF); eof {
		c.open = false
		c.frames = nil
	}
	if f, ok := ev.(rv.StatusFrame); ok {
		c.running = f.Status.Phase == core.Running
	}
	w.log("frame %T on %s", ev, c.run)
	w.step(loop.Frame{Ev: ev})
}

// crash ends the daemon: each outstanding effect ran or not, the
// daemon's locks and connections close, the replies it owed are lost.
func (w *world) crash() {
	w.log("crash")
	w.parked, w.parkedOrder = map[loop.EffectID]parkedResult{}, nil
	for _, id := range slices.Clone(w.outOrder) {
		e := w.remove(id)
		if _, ok := e.(loop.Arm); ok || w.rng.IntN(2) == 0 {
			continue
		}
		w.log("  ran %s", describe(e))
		w.exec(e, saveOK)
	}
	w.down()
	w.boot()
}

// down is what the daemon's end leaves behind.
func (w *world) down() {
	for _, d := range w.dirs {
		d.daemonLock = false
	}
	for _, c := range w.conns {
		c.open, c.held, c.frames = false, false, nil
	}
	for s, l := range w.last {
		if l.kind == reqStart {
			if wt := w.waiters[l.waiter]; wt == nil || wt.outcome.Kind != loop.OK {
				w.last[s] = lastReq{} // never acknowledged: the user cannot rely on it
			}
		}
	}
	w.checkState()
}

// reboot is the computer's restart: every shim and child ends without
// end.json, the daemon with them, and the boot id changes.
func (w *world) reboot() {
	w.log("reboot")
	w.parked, w.parkedOrder = map[loop.EffectID]parkedResult{}, nil
	for _, id := range w.dirIDs() {
		if d := w.dirs[id]; d.shim || d.alive {
			d.shim, d.alive, d.rebooted = false, false, d.end == nil
		}
	}
	w.bootID++
	w.down()
	w.boot()
}

func (w *world) writeDisk(img loop.Image) {
	w.disk = &img
	w.checkImage(img)
}

func describe(e loop.Effect) string {
	switch x := e.(type) {
	case loop.RunEffect:
		return fmt.Sprintf("%T(%s)#%d", x.E, rv.RunOf(x.E), x.ID)
	case loop.Save:
		return fmt.Sprintf("Save(rev %d, final %v, wanted %v, applied %v)#%d", x.Rev, x.Final, x.Image.Wanted, x.Image.Applied, x.ID)
	case loop.WriteSignal:
		return fmt.Sprintf("WriteSignal(%s, n %d, sig %d)#%d", x.Run, x.N, x.Sig, x.ID)
	case loop.Arm:
		return fmt.Sprintf("Arm(%dms)#%d", x.After/loop.Millisecond, x.ID)
	}
	return fmt.Sprintf("%T%+v", e, e)
}
