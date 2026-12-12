package explore

import (
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	rv "github.com/padmk/portside/internal/supervisor/runview"
)

// topo is a starting configuration: the servers, the launcher, the
// servers each core restores on its own, and run directories left from
// before the first daemon.
type topo struct {
	Name   string
	Config []server
	Reload []server // the configuration a reload sets, if any
	Scope  bool
	Wanted []string
	Dirs   []dir
}

// level is one exhaustive search per topology within a budget. With
// Linear, a crash is not searched further: from every state each crash is
// followed by a fair run alone, the rebuild of section 11.1, so crashes
// add a linear factor; without it, the search goes on exhaustively after
// the crash with the rest of the budget.
type level struct {
	Name   string
	Budget budget
	Linear bool
	Topos  []topo
}

var (
	plainA = topo{Name: "plain", Config: []server{{"a", 1}}, Wanted: []string{"a"}}
	scopeA = topo{Name: "scope", Config: []server{{"a", 1}}, Scope: true, Wanted: []string{"a"}}
	rename = topo{Name: "rename", Config: []server{{"a", 1}}, Reload: []server{{"c", 1}}, Wanted: []string{"a"}}
	move   = topo{Name: "move", Config: []server{{"a", 1}}, Reload: []server{{"a", 2}}, Wanted: []string{"a"}}
	twoAB  = topo{Name: "two", Config: []server{{"a", 1}, {"b", 2}}, Wanted: []string{"a", "b"}}
	// blocked: a run of a left with an unreadable spec.json, so the first
	// daemon's inventory holds admission, and b to spawn.
	blocked = topo{Name: "blocked", Config: []server{{"a", 1}, {"b", 2}}, Wanted: []string{"a"},
		Dirs: []dir{{ID: "r0", Where: visible, Server: "a", Port: 1, Boot: 1, SpecBad: true}}}
	topos = []topo{plainA, scopeA, rename, move, twoAB, blocked}
)

// fastLevels run in go test's default; deepLevels with SHIM_EXPLORE=deep.
func fastLevels() []level {
	return []level{
		{Name: "requests", Budget: budget{Req: 2, Crash: 1}, Linear: true, Topos: []topo{plainA}},
		{Name: "rename", Budget: budget{Req: 2}, Linear: true, Topos: []topo{rename}},
		{Name: "adversary", Budget: budget{Req: 1, Kernel: 1, Fault: 1}, Linear: true, Topos: []topo{plainA}},
		{Name: "kernel", Budget: budget{Kernel: 1, Fault: 1, Crash: 1}, Linear: true, Topos: []topo{plainA, scopeA}},
		{Name: "crash", Budget: budget{Crash: 3}, Topos: []topo{plainA}},
		{Name: "move", Budget: budget{Req: 1, Crash: 1}, Topos: []topo{move}},
		{Name: "blocked", Budget: budget{Req: 1, Kernel: 1, Fault: 1, Crash: 1}, Linear: true, Topos: []topo{blocked}},
		{Name: "rebuild", Budget: budget{Crash: 1}, Linear: true, Topos: []topo{twoAB}},
	}
}

func deepLevels() []level {
	return append(fastLevels(),
		level{Name: "all", Budget: budget{Req: 1, Kernel: 1, Fault: 1, Crash: 1}, Linear: true, Topos: []topo{plainA, scopeA, rename, move}},
		level{Name: "requests2", Budget: budget{Req: 2, Kernel: 1}, Linear: true, Topos: []topo{plainA}},
		level{Name: "faults2", Budget: budget{Req: 2, Fault: 1}, Linear: true, Topos: []topo{plainA}},
		level{Name: "kernel2", Budget: budget{Kernel: 2, Fault: 1, Crash: 1}, Linear: true, Topos: []topo{scopeA}},
		level{Name: "crash2", Budget: budget{Kernel: 1, Fault: 1, Crash: 2}, Linear: true, Topos: []topo{plainA}},
		level{Name: "two", Budget: budget{Kernel: 1, Crash: 1}, Linear: true, Topos: []topo{twoAB}},
		level{Name: "two-faults", Budget: budget{Fault: 1, Crash: 1}, Linear: true, Topos: []topo{twoAB}},
	)
}

func initial(t topo, b budget) *world {
	return &world{Boot: 1, Config: slices.Clone(t.Config), Left: b, Dirs: slices.Clone(t.Dirs)}
}

// pathNode is the action that reached a state, linked to its parent.
type pathNode struct {
	a      action
	parent *pathNode
}

// trace replays the path from the start and describes each action with
// the world it acted on.
func (p *pathNode) trace(t *topo, b budget) string {
	var acts []action
	for ; p != nil; p = p.parent {
		acts = append(acts, p.a)
	}
	slices.Reverse(acts)
	return replay(initial(*t, b), t, acts, "")
}

func replay(w *world, t *topo, acts []action, prefix string) string {
	var b strings.Builder
	for i, a := range acts {
		fmt.Fprintf(&b, "  %s%3d %s\n", prefix, i+1, w.describe(a))
		w.apply(a, t)
	}
	return b.String()
}

// describe names an action and, for an effect, what it does.
func (w *world) describe(a action) string {
	s := a.String()
	switch a.Kind {
	case aShimEffect:
		if sh := w.shim(a.Pid); sh != nil && len(sh.Queue) > 0 {
			s += fmt.Sprintf(" [%s] %T%+v", sh.Run, sh.Queue[0], sh.Queue[0])
		}
	case aShimResult:
		if sh := w.shim(a.Pid); sh != nil {
			s += fmt.Sprintf(" [%s] %T%+v", sh.Run, sh.Result, sh.Result)
		}
	case aDaemonEffect:
		if d := w.daemon(a.Pid); d != nil {
			if i := slices.IndexFunc(d.Queue, func(e rv.Effect) bool { return rv.RunOf(e) == a.Lane }); i >= 0 {
				s += fmt.Sprintf(" %T%+v", d.Queue[i], d.Queue[i])
			}
		}
	case aDaemonResult:
		if d := w.daemon(a.Pid); d != nil {
			if i := slices.IndexFunc(d.Pending, func(p pending) bool { return p.Lane == a.Lane }); i >= 0 {
				s += fmt.Sprintf(" %T%+v", d.Pending[i].Ev, d.Pending[i].Ev)
			}
		}
	case aShimRead:
		if sh := w.shim(a.Pid); sh != nil {
			if c := w.conn(sh.Core.Conn); c != nil && len(c.ToShim) > 0 {
				s += fmt.Sprintf(" conn %d %+v", c.ID, c.ToShim[0])
			} else {
				s += " end of file"
			}
		}
	case aDaemonFrame:
		if d := w.daemon(a.Pid); d != nil {
			if r := d.Core.Run(a.Arg); r != nil {
				if c := w.conn(r.Conn()); c != nil && len(c.ToDaemon) > 0 {
					s += fmt.Sprintf(" conn %d %+v", c.ID, c.ToDaemon[0])
				} else {
					s += " end of file"
				}
			}
		}
	default:
	}
	return s
}

type found struct {
	what  string
	trace string
}

type result struct {
	states, fairSteps int
	truncated         string
	elapsed           time.Duration
	found             []found
}

// node is a state waiting to be expanded: its parent and the action from
// there, so that siblings share one world; the root has w.
type node struct {
	w      *world
	parent *world
	path   *pathNode
}

func (n node) world(t *topo) *world {
	if n.w != nil {
		return n.w
	}
	w := n.parent.clone()
	w.apply(n.path.a, t)
	return w
}

// search is the exhaustive search of section 11.1: depth first over every
// interleaving within the budget, with the safety checks at every state
// and a fair run from every state for the progress properties. Workers
// share the visited set and take nodes from a shared stack.
func search(t topo, b budget, linear bool, workers int, maxHeap uint64) result {
	var (
		mu      sync.Mutex
		cond    = sync.NewCond(&mu)
		stack   []node
		idle    int
		res     result
		visited = newKeySet()
		states  atomic.Int64
		fsteps  atomic.Int64
		stop    atomic.Bool
	)
	start := time.Now()
	w0 := initial(t, b)
	visited.add(w0.key())
	stack = append(stack, node{w: w0})
	report := func(what string, p *pathNode, extra string) {
		mu.Lock()
		defer mu.Unlock()
		if len(res.found) < 5 {
			res.found = append(res.found, found{what: what, trace: p.trace(&t, b) + extra})
		}
		stop.Store(true)
	}
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				mu.Lock()
				for len(stack) == 0 && idle < workers-1 && !stop.Load() {
					idle++
					cond.Wait()
					idle--
				}
				if len(stack) == 0 || stop.Load() {
					stop.Store(true)
					cond.Broadcast()
					mu.Unlock()
					return
				}
				n := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				mu.Unlock()
				nw := n.world(&t)
				var kids []node
				for _, a := range nw.enumerate(&t) {
					c := nw.clone()
					c.apply(a, &t)
					c.checkState()
					p := &pathNode{a: a, parent: n.path}
					if len(c.viol) > 0 {
						report(c.viol[0], p, "")
						continue
					}
					if linear && a.Cost == costCrash && c.Left.Crash == 0 {
						if v, extra, k := fairRun(c, &t, visited); v != "" {
							report(v, p, extra)
						} else {
							fsteps.Add(int64(k))
						}
						continue
					}
					if !visited.add(c.key()) {
						continue
					}
					if v, extra, k := fairRun(c, &t, visited); v != "" {
						report(v, p, extra)
					} else {
						fsteps.Add(int64(k))
					}
					if s := states.Add(1); s%4096 == 0 && heapOver(maxHeap) {
						mu.Lock()
						res.truncated = fmt.Sprintf("heap over %d MB at %d states", maxHeap>>20, s)
						mu.Unlock()
						stop.Store(true)
					}
					kids = append(kids, node{parent: nw, path: p})
				}
				mu.Lock()
				stack = append(stack, kids...)
				cond.Broadcast()
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	res.states, res.fairSteps, res.elapsed = int(states.Load()), int(fsteps.Load()), time.Since(start)
	return res
}

// fairRun runs w without adversary until it is quiet, or around a cycle to
// a quiet state, and checks progress there. States already known to end
// well are not run again: the set holds them with the fair bit.
func fairRun(w0 *world, t *topo, ok *keySet) (string, string, int) {
	w := w0.clone()
	fairTrail := func(acts []action) string {
		return "  then, fair:\n" + replay(w0.clone(), t, acts, "f")
	}
	seen := map[stateKey]bool{}
	var keys []stateKey
	var trail []action
	done := func() {
		for _, k := range keys {
			ok.fairDone(k)
		}
	}
	for steps := 0; steps < fairCap; steps++ {
		k := w.key()
		if ok.fairOK(k) {
			done()
			return "", "", steps
		}
		if seen[k] {
			for range 2 * len(keys) {
				if w.quiet(t) {
					break
				}
				a, _ := w.fairNext(t)
				trail = append(trail, a)
				w.apply(a, t)
				if w.checkState(); len(w.viol) > 0 {
					return w.viol[0], fairTrail(trail), steps
				}
			}
			if !w.quiet(t) {
				return "progress: a fair run cycles without a quiet state", fairTrail(trail), steps
			}
			if a, more := w.newTimer(t, seen); more { // every armed timer fires in time
				trail = append(trail, a)
				w.apply(a, t)
				if w.checkState(); len(w.viol) > 0 {
					return w.viol[0], fairTrail(trail), steps
				}
				continue
			}
			if v := w.progress(); v != "" {
				return v, fairTrail(trail), steps
			}
			done()
			return "", "", steps
		}
		seen[k] = true
		keys = append(keys, k)
		a, more := w.fairNext(t)
		if !more {
			if v := w.progress(); v != "" {
				return v, fairTrail(trail), steps
			}
			done()
			return "", "", steps
		}
		trail = append(trail, a)
		w.apply(a, t)
		w.checkState()
		if len(w.viol) > 0 {
			return w.viol[0], fairTrail(trail), steps
		}
	}
	return "progress: a fair run does not settle", fairTrail(trail), fairCap
}

// newTimer is the first armed timer, by rank, that leads to a state the
// fair run has not seen.
func (w *world) newTimer(t *topo, seen map[stateKey]bool) (action, bool) {
	var timers []action
	for _, a := range w.enumerate(t) {
		if isTimer(a) && !(a.Kind == aServiceStart && w.Marker == markerDetach) {
			a.Cost = free // a quiet state: time passes
			timers = append(timers, a)
		}
	}
	slices.SortStableFunc(timers, func(a, b action) int { return timerRank(a) - timerRank(b) })
	for _, a := range timers {
		c := w.clone()
		c.apply(a, t)
		if !seen[c.key()] {
			return a, true
		}
	}
	return action{}, false
}

// fairCap bounds a fair run; the longest clean ones take about 100 steps.
const fairCap = 400

// keySet holds state keys, sharded for the workers: bit 1 marks a state
// the search reached, bit 2 one whose fair run ended well.
type keySet struct{ shards [64]keyShard }

type keyShard struct {
	mu sync.Mutex
	m  map[stateKey]uint8
}

func newKeySet() *keySet {
	s := &keySet{}
	for i := range s.shards {
		s.shards[i].m = map[stateKey]uint8{}
	}
	return s
}

// add marks k reached and reports whether it was new.
func (s *keySet) add(k stateKey) bool { return s.set(k, 1) }

// fairDone marks k's fair run checked.
func (s *keySet) fairDone(k stateKey) { s.set(k, 2) }

func (s *keySet) set(k stateKey, bit uint8) bool {
	sh := &s.shards[k[0]%64]
	sh.mu.Lock()
	defer sh.mu.Unlock()
	old := sh.m[k]
	sh.m[k] = old | bit
	return old&bit == 0
}

func (s *keySet) fairOK(k stateKey) bool {
	sh := &s.shards[k[0]%64]
	sh.mu.Lock()
	defer sh.mu.Unlock()
	return sh.m[k]&2 != 0
}

// heapOver is whether the live heap after the last collection passed
// limit.
func heapOver(limit uint64) bool {
	s := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
	metrics.Read(s)
	return s[0].Value.Uint64() > limit
}

func envInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v > 0 {
		return v
	}
	return def
}

// TestExplore runs the levels: fastLevels by default, deepLevels with
// SHIM_EXPLORE=deep. SHIM_EXPLORE_WORKERS (at most 4) and SHIM_EXPLORE_MEM
// (MB, default 1024, at most 1500) bound the resources: the process's soft
// memory limit is SHIM_EXPLORE_MEM, and a search whose live heap passes
// 70% of it stops and fails as truncated.
func TestExplore(t *testing.T) {
	levels := fastLevels()
	if os.Getenv("SHIM_EXPLORE") == "deep" {
		levels = deepLevels()
		if n := os.Getenv("SHIM_EXPLORE_LEVEL"); n != "" {
			levels = slices.DeleteFunc(levels, func(l level) bool { return l.Name != n })
		}
	}
	workers := min(envInt("SHIM_EXPLORE_WORKERS", min(runtime.GOMAXPROCS(0), 4)), 4)
	limit := uint64(min(envInt("SHIM_EXPLORE_MEM", 1024), 1500)) << 20
	defer debug.SetMemoryLimit(debug.SetMemoryLimit(int64(limit)))
	maxHeap := limit / 10 * 7
	if v := os.Getenv("SHIM_EXPLORE_BUDGET"); v != "" {
		var b budget
		if _, err := fmt.Sscanf(v, "%d,%d,%d,%d", &b.Req, &b.Kernel, &b.Fault, &b.Crash); err != nil {
			t.Fatalf("SHIM_EXPLORE_BUDGET=%q: want requests,kernel,faults,crashes", v)
		}
		levels = []level{{Name: "env", Budget: b, Linear: os.Getenv("SHIM_EXPLORE_LINEAR") != "0", Topos: topos}}
		if n := os.Getenv("SHIM_EXPLORE_TOPO"); n != "" {
			levels[0].Topos = slices.DeleteFunc(levels[0].Topos, func(tp topo) bool { return tp.Name != n })
			if len(levels[0].Topos) == 0 {
				t.Fatalf("SHIM_EXPLORE_TOPO=%q names no topology", n)
			}
		}
	}
	for _, l := range levels {
		for _, tp := range l.Topos {
			debug.FreeOSMemory() // the last search's sets are garbage now
			r := search(tp, l.Budget, l.Linear, workers, maxHeap)
			t.Logf("%s/%s: %d states, %d fair steps, %s", l.Name, tp.Name, r.states, r.fairSteps, r.elapsed.Round(time.Millisecond))
			for _, f := range r.found {
				t.Errorf("%s/%s: %s\n%s", l.Name, tp.Name, f.what, f.trace)
			}
			if r.truncated != "" {
				t.Errorf("%s/%s: truncated: %s", l.Name, tp.Name, r.truncated)
			}
		}
	}
}
