package check

import (
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/padmk/portside/internal/supervisor/loop"
	rv "github.com/padmk/portside/internal/supervisor/runview"
)

// defs is the search's configuration: a server that restarts, one that
// does not, a third on the first one's port, a fourth that always
// restarts and needs the second and a task.
var defs = []loop.ServerDef{
	{Name: "a", Port: 1, Restart: loop.RestartOnFailure, Enabled: true},
	{Name: "b", Port: 2, Enabled: true},
	{Name: "c", Port: 1},
	{Name: "d", Port: 3, Restart: loop.RestartAlways, DependsOn: []string{"b", "t"}, Enabled: true},
	{Name: "t", Task: true},
}

type budget struct {
	walks, steps, requests, crashes int
}

// The fast budget runs in make check in seconds; LOOP_CHECK=deep is
// about thirty times longer.
func searchBudget() budget {
	if os.Getenv("LOOP_CHECK") == "deep" {
		return budget{walks: 1_000_000, steps: 500, requests: 16, crashes: 4}
	}
	return budget{walks: 60_000, steps: 300, requests: 12, crashes: 3}
}

// TestSearch runs seeded random walks; LOOP_CHECK_SEED replays one and
// prints its trace.
func TestSearch(t *testing.T) {
	b := searchBudget()
	if s := os.Getenv("LOOP_CHECK_SEED"); s != "" {
		seed, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		w := runWalk(seed, b)
		t.Log(strings.Join(w.trace, "\n"))
		if w.bad != "" {
			t.Fatalf("seed %d: %s", seed, w.bad)
		}
		return
	}
	start := time.Now()
	var next, quiet atomic.Uint64
	var mu sync.Mutex
	var first *world
	var firstSeed uint64
	var wg sync.WaitGroup
	for range min(4, runtime.GOMAXPROCS(0)) {
		wg.Go(func() {
			for {
				seed := next.Add(1)
				if seed > uint64(b.walks) {
					return
				}
				w := runWalk(seed, b)
				if w.live {
					quiet.Add(1)
				}
				if w.bad != "" {
					mu.Lock()
					if first == nil || seed < firstSeed {
						first, firstSeed = w, seed
					}
					mu.Unlock()
					return
				}
			}
		})
	}
	wg.Wait()
	if first != nil {
		tail := first.trace[max(0, len(first.trace)-60):]
		t.Fatalf("seed %d: %s\n(replay with LOOP_CHECK_SEED=%d)\n%s", firstSeed, first.bad, firstSeed, strings.Join(tail, "\n"))
	}
	// The liveness checks must not be vacuous.
	if q := quiet.Load(); q < uint64(b.walks)/4 {
		t.Fatalf("only %d of %d walks became quiet before their end", q, b.walks)
	}
	t.Logf("%d walks, %d quiet, in %v", b.walks, quiet.Load(), time.Since(start).Round(time.Millisecond))
}

// runWalk is one walk: random actions, then a quiet phase with liveness
// checks, then a shutdown and Close.
func runWalk(seed uint64, b budget) *world {
	w := newWorld(seed, defs)
	reqs, crashes := 0, 0
	// Half the walks shut down in their last quarter; the others end
	// quiet and serving, where the liveness checks apply.
	shutdowns := w.rng.IntN(2) == 0
	for i := 0; i < b.steps && w.bad == ""; i++ {
		w.act(b, shutdowns && i >= b.steps*3/4, &reqs, &crashes)
	}
	if w.bad != "" {
		return w
	}
	if w.quiesce() && !w.shutAsked {
		w.live = true
		w.checkLive()
		w.checkCurrent()
	}
	if !w.closeAsked {
		if !w.shutAsked {
			w.request(pick(w, "shutdown", "shutdown-all"), "")
			w.quiesce()
		}
		w.request("close", "")
	}
	w.quiesce()
	if w.bad == "" && !w.st.Closed() {
		w.fail("Close did not finish")
	}
	if w.bad == "" {
		w.checkClosed()
	}
	return w
}

func pick(w *world, a, b string) string {
	if w.rng.IntN(2) == 0 {
		return a
	}
	return b
}

// act takes one random action; a shutdown only late in the walk.
func (w *world) act(b budget, late bool, reqs, crashes *int) {
	type choice struct {
		weight int
		do     func()
	}
	// The executor delivers a timer that is due before any other input.
	if id := w.dueTimer(); id != 0 {
		w.answer(id, 0)
		return
	}
	w.checkDeadlines()
	var cs []choice
	var effects, timers []loop.EffectID
	for _, id := range w.outOrder {
		if _, ok := w.out[id].(loop.Arm); ok {
			timers = append(timers, id)
		} else {
			effects = append(effects, id)
		}
	}
	if len(effects) > 0 {
		cs = append(cs, choice{12, func() {
			id := effects[w.rng.IntN(len(effects))]
			w.answer(id, w.variant(w.out[id]))
		}})
	}
	if len(effects) > 0 {
		cs = append(cs, choice{4, func() {
			id := effects[w.rng.IntN(len(effects))]
			w.park(id, w.variant(w.out[id]))
		}})
	}
	if len(w.parkedOrder) > 0 {
		cs = append(cs, choice{6, func() { w.deliverParked(w.parkedOrder[w.rng.IntN(len(w.parkedOrder))]) }})
	}
	if len(timers) > 0 {
		// A timer may also fire early: time is only an order here.
		cs = append(cs, choice{2, func() { w.answer(timers[w.rng.IntN(len(timers))], 0) }})
		cs = append(cs, choice{2, func() {
			w.now += loop.Duration(w.rng.IntN(20)) * loop.Second
			w.log("time is %ds", w.now/loop.Second)
		}})
	}
	var withFrames []uint64
	for _, id := range w.connIDs() {
		if c := w.conns[id]; c.open && len(c.frames) > 0 {
			withFrames = append(withFrames, id)
		}
	}
	if len(withFrames) > 0 {
		cs = append(cs, choice{8, func() { w.deliver(withFrames[w.rng.IntN(len(withFrames))]) }})
	}
	if len(w.misc) > 0 {
		cs = append(cs, choice{1, w.deliverMisc})
	}
	var alive []*dir
	for _, id := range w.dirIDs() {
		if d := w.dirs[id]; d.alive {
			alive = append(alive, d)
		}
	}
	if len(alive) > 0 {
		cs = append(cs, choice{1, func() {
			d := alive[w.rng.IntN(len(alive))]
			code, up := w.rng.IntN(2), int64(1000)
			if w.rng.IntN(3) == 0 {
				up = 120_000
			}
			w.log("child of %s exits with code %d after %dms", d.id, code, up)
			w.childEnds(d, code, up)
			w.checkState()
		}})
	}
	if *reqs < b.requests && !w.closeAsked {
		cs = append(cs, choice{4, func() {
			*reqs++
			w.randomRequest()
		}})
	}
	var ready []*dir
	for _, d := range alive {
		if def, ok := w.defOf(d.server); ok && !def.Task {
			ready = append(ready, d)
		}
	}
	if len(ready) > 0 {
		cs = append(cs, choice{3, func() {
			d := ready[w.rng.IntN(len(ready))]
			w.check(d, w.rng.IntN(4) != 0)
		}})
	}
	if *crashes < b.crashes {
		cs = append(cs, choice{1, func() {
			*crashes++
			if w.rng.IntN(4) == 0 {
				w.reboot()
				return
			}
			w.crash()
		}})
	}
	if late && !w.shutAsked && !w.closeAsked {
		cs = append(cs, choice{1, func() {
			w.shutAsked = true
			w.request(pick(w, "shutdown", "shutdown-all"), "")
		}})
	}
	if !w.closeAsked && w.shutAsked {
		cs = append(cs, choice{1, func() { w.request("close", "") }})
	}
	total := 0
	for _, c := range cs {
		total += c.weight
	}
	if total == 0 {
		return
	}
	n := w.rng.IntN(total)
	for _, c := range cs {
		if n < c.weight {
			c.do()
			break
		}
		n -= c.weight
	}
	if w.st.Closed() && w.bad == "" && *crashes < b.crashes {
		// The daemon exits; the next one starts.
		w.checkClosed()
		*crashes++
		w.crash()
	}
}

// randomRequest is one of the user's requests, or one of the shell's
// own: a watch restart, a memory stop, a free port.
func (w *world) randomRequest() {
	all := append(names(w.defs), copyDef.Name)
	server := all[w.rng.IntN(len(all))]
	switch n := w.rng.IntN(20); {
	case n < 6:
		w.request("start", server)
	case n < 11:
		w.request("stop", server)
	case n < 12:
		w.request("start-ready", server)
	case n < 13:
		w.request("schedule", server)
	case n < 14:
		if other := all[w.rng.IntN(len(all))]; other != server && w.rng.IntN(2) == 0 {
			server += "+" + other
		}
		w.request("restart", server)
	case n < 15:
		w.request("reload", "")
	case n < 16:
		w.request("addcopy", "")
	case n < 17:
		w.request("dismiss", copyDef.Name)
	case n < 19:
		if d := w.runOf(server); d != nil && d.alive {
			d.exempt = true
			if n == 17 {
				d.memory = true
				w.log("over memory %s", d.id)
				w.step(loop.OverMemory{Name: server, Record: w.recordOf(server), Run: d.id, Note: "over its memory limit"})
			} else {
				w.log("files changed for %s", d.id)
				// A watch restart is a start request: it starts a new
				// round of the budget (R-watch).
				w.crashArmed[server], w.auto[server], w.owed[server] = false, 0, true
				w.step(loop.WatchRestart{Name: server, Record: w.recordOf(server), Run: d.id})
			}
		}
	default:
		w.log("port of %s free", server)
		w.step(loop.PortFree{Name: server})
	}
}

func (w *world) deliverMisc() {
	ev := w.misc[0]
	w.misc = w.misc[1:]
	w.log("child exit of %s", rv.RunOf(ev))
	w.step(loop.Frame{Ev: ev})
}

// variant picks how an effect's execution goes: most work, some fail.
func (w *world) variant(e loop.Effect) int {
	switch x := e.(type) {
	case loop.Save:
		switch n := w.rng.IntN(20); {
		case n < 14:
			return saveOK
		case n < 17:
			return saveFailBefore
		default:
			return saveFailAfter
		}
	case loop.Stage:
		if w.rng.IntN(10) == 0 {
			return 1
		}
	case loop.RunEffect:
		switch x.E.(type) {
		case rv.StageDir, rv.Publish:
			if w.rng.IntN(10) == 0 {
				return 1
			}
		case rv.CreateSettled:
			if w.rng.IntN(8) == 0 {
				return 1
			}
		}
	case loop.Retire:
		if w.rng.IntN(3) == 0 {
			return 1 // the rename fails
		}
	}
	return 0
}

// quiesce carries out everything outstanding, every effect working, and
// fires timers shortest first, until nothing is left; false when the
// bound is reached first.
func (w *world) quiesce() bool {
	checked := map[string]bool{}
	for range 20000 {
		if w.bad != "" || w.st.Closed() {
			return w.bad == ""
		}
		if len(w.parkedOrder) > 0 {
			w.deliverParked(w.parkedOrder[0])
			continue
		}
		var timer loop.EffectID
		done := false
		for _, id := range w.outOrder {
			if _, ok := w.out[id].(loop.Arm); !ok {
				w.answer(id, 0)
				done = true
				break
			}
			if timer == 0 || w.due[id] < w.due[timer] {
				timer = id
			}
		}
		if done {
			continue
		}
		if id := w.firstFrame(); id != 0 {
			w.deliver(id)
			continue
		}
		if len(w.misc) > 0 {
			w.deliverMisc()
			continue
		}
		// The executor's checks find every running child ready.
		if d := w.unchecked(checked); d != nil {
			checked[d.id] = true
			w.check(d, true)
			continue
		}
		if timer == 0 {
			return true
		}
		w.now = max(w.now, w.due[timer])
		w.answer(timer, 0)
	}
	return false
}

// unchecked is a running child no check reported ready, if any.
func (w *world) unchecked(checked map[string]bool) *dir {
	for _, id := range w.dirIDs() {
		d := w.dirs[id]
		if def, ok := w.defOf(d.server); d.alive && !d.told && !checked[id] && ok && !def.Task {
			return d
		}
	}
	return nil
}

// dueTimer is the outstanding timer due first, if one is due now.
func (w *world) dueTimer() loop.EffectID {
	var id loop.EffectID
	for _, x := range w.outOrder {
		if d, ok := w.due[x]; ok && d <= w.now && (id == 0 || d < w.due[id]) {
			id = x
		}
	}
	return id
}

func (w *world) firstFrame() uint64 {
	for _, id := range w.connIDs() {
		if c := w.conns[id]; c.open && len(c.frames) > 0 {
			return id
		}
	}
	return 0
}

// checkLive is the liveness of a daemon left quiet: every run that ended
// is settled and removed (L1), every waiter of this daemon was answered
// (L2), and no child runs for a server whose last request is a Stop
// answered OK (L3).
func (w *world) checkLive() {
	for _, id := range w.dirIDs() {
		if d := w.dirs[id]; d.end != nil && d.state != gone {
			w.fail("L1: %s ended and is not settled and removed when the daemon is quiet", id)
		}
	}
	for id, wt := range w.waiters {
		if wt.epoch == w.epoch && wt.replies == 0 {
			w.fail("L2: waiter %d (%s %s) not answered when the daemon is quiet", id, wt.kind, wt.server)
		}
	}
	for _, id := range w.dirIDs() {
		d := w.dirs[id]
		l := w.last[d.server]
		if wt := w.waiters[l.waiter]; d.alive && l.kind == reqStop && wt != nil && wt.outcome.Kind == loop.OK {
			w.fail("L3: %s of %s runs after its Stop was answered OK", id, d.server)
		}
	}
}
