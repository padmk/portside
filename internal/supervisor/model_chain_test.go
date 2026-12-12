package supervisor

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/padmk/portside/internal/config"
)

// TestModelChain drives a chain of dependencies, cache <- db <- migrate (a
// task) <- api <- web, where web also depends on cache directly, so one of
// its prerequisites can stop while it waits for the other, through random starts, stops and restarts of any
// server (alone or several at once, as a bulk request sends them), exits
// of any leader with code 0 or 1, listeners lost while the leader lives,
// servers that never listen, the passing of time (automatic restarts) and
// upgrades in place, without waiting for any of
// them to settle. The servers with a port listen on it for real while they
// are up (fakesys_test.go), so readiness is what the supervisor probes.
//
// What is correct comes only from the test's own config, its commands and
// the fake process table. When the fake system starts a process, each of
// the server's direct prerequisites in the config must be ready
// (configuration.md: depends_on names "servers that must be running (and
// ready) before this one starts, and tasks that must have finished with
// code 0"): a server's leader alive and listening, a task's latest run
// ended with code 0. The one exception is a prerequisite that stops being
// ready between the supervisor's last check and the launch, which no
// supervisor can prevent: one whose readiness ended at most chainSlack
// before the server's port was released for the start (the point every
// start of a server with a port passes after its dependencies were waited
// for, before its preflight), or, for a task, which has no port, at most
// chainSlack before the launch. This holds for every start, automatic
// restarts among them. Besides, a server never has two live process
// groups, and a daemon an upgrade replaced starts nothing.
//
// Across all the runs, web must have started at least once, and some
// start must have found its prerequisite's prerequisite started only as a
// dependency, with no command naming it since its previous run: a test in
// which dependents never launch checks nothing, so it fails.
func TestModelChain(t *testing.T) {
	defer modelRun(chainChecks, chainSteps)()
	var floor chainFloor
	rapid.Check(t, func(t *rapid.T) {
		c := newChain(t, &floor)
		defer c.cleanup()
		steps := logSteps(map[string]func(*rapid.T){
			"Start":   func(t *rapid.T) { c.command(t, "start") },
			"Restart": func(t *rapid.T) { c.command(t, "restart") },
			// What undoes progress, under one step so that it is at most as
			// common as a start: a stop, a fault or an upgrade in place.
			// Each run draws how often it happens, from never to every
			// time; the calm runs are the ones in which the chain gets far.
			"Disrupt": func(t *rapid.T) {
				if rapid.IntRange(1, 3).Draw(t, "chance") > c.disruption {
					return
				}
				switch rapid.SampledFrom([]string{"stop", "fault", "upgrade"}).Draw(t, "disruption") {
				case "stop":
					c.command(t, "stop")
				case "fault":
					c.fault(t)
				default:
					c.upgrade()
				}
			},
			// The task's run succeeds. A fault can end it too; this makes
			// it common enough for the chain to get past it.
			"TaskDone": func(t *rapid.T) {
				c.w.mu.Lock()
				defer c.w.mu.Unlock()
				p := c.w.liveLocked(c.dir("migrate"))
				if p == nil {
					t.Skip("the task does not run")
				}
				c.w.exitLocked(p, 0, true)
			},
			"Tick": func(t *rapid.T) {
				c.tick(rapid.SampledFrom([]time.Duration{time.Second, 5 * time.Second, 30 * time.Second, 2 * time.Minute}).Draw(t, "by"))
			},
			// Real time passes, in which readiness probes run: a moment,
			// or until the next process starts.
			"Pause": func(t *rapid.T) {
				time.Sleep(time.Duration(rapid.IntRange(0, 50).Draw(t, "ms")) * time.Millisecond)
			},
			"Wait": func(*rapid.T) { c.waitSpawn(chainWait) },
		})
		steps[""] = c.check
		// Half the runs begin with the whole chain up, so that faults and
		// commands meet dependents that run.
		if rapid.Bool().Draw(t, "up first") {
			c.up(chainDeepest)
		}
		t.Repeat(steps)
	})
	if !t.Failed() {
		floor.require(t)
	}
}

// chainNode is a server of the chain as the test's config writes it.
type chainNode struct {
	name string
	task bool
	deps []string // direct prerequisites
}

var chainNodes = []chainNode{
	{name: "cache"},
	{name: "db", deps: []string{"cache"}},
	{name: "migrate", task: true, deps: []string{"db"}},
	{name: "api", deps: []string{"migrate"}},
	{name: "web", deps: []string{"api", "cache"}}, // two direct prerequisites
}

// chainChecks and chainSteps are the runs by default and their average
// number of steps: the real time readiness takes bounds how many fit in a
// go test. -rapid.checks and -rapid.steps choose others.
const (
	chainChecks = 12
	chainSteps  = 50
)

// chainDeepest is the end of the chain, which starts last.
const chainDeepest = "web"

// chainSlack is how long before the release of a server's port, or a
// task's launch, a prerequisite may have stopped being ready without
// failing the check: the time from the supervisor's last look at it to
// that point.
const chainSlack = 100 * time.Millisecond

// chainWait is the longest Wait: a little more than the probe interval of
// a starting server, after which a server that listens is ready.
const chainWait = startingProbe + 50*time.Millisecond

// chainWaits is how long the Wait steps of one run take at most together.
const chainWaits = 2 * time.Second

func chainNames() []string {
	names := make([]string, len(chainNodes))
	for i, n := range chainNodes {
		names[i] = n.name
	}
	return names
}

// chainServers are the servers with a port.
func chainServers() []string {
	var names []string
	for _, n := range chainNodes {
		if !n.task {
			names = append(names, n.name)
		}
	}
	return names
}

func chainNodeOf(name string) chainNode {
	i := slices.IndexFunc(chainNodes, func(n chainNode) bool { return n.name == name })
	return chainNodes[i]
}

// chainFloor counts, across the runs, what shows that the chain ran: starts
// of its deepest server, and starts whose prerequisite's prerequisite runs
// a run that no command of the test named.
type chainFloor struct {
	mu                sync.Mutex
	deepest, indirect int
}

func (f *chainFloor) require(t *testing.T) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t.Logf("%s started %d times; %d starts had a two-hop prerequisite started only as a dependency", chainDeepest, f.deepest, f.indirect)
	if f.deepest == 0 {
		t.Errorf("%s never started: the runs did not exercise the chain", chainDeepest)
	}
	if f.indirect == 0 {
		t.Error("no start had a two-hop prerequisite started only as a dependency")
	}
}

type chain struct {
	w       *fakeWorld
	s       *Supervisor
	root    string
	ports   map[string]int
	byPort  map[int]string
	restart map[string]string
	// disruption is how many of 3 Disrupt steps act.
	disruption int
	// waits is the real time Wait steps may still take in this run, which
	// bounds the run's length.
	waits    time.Duration
	daemon   int
	calls    *sync.WaitGroup
	replaced []*Supervisor
	floor    *chainFloor

	// Under w.mu: the servers the test started or restarted by name since
	// their latest run began; whether a server's latest run began without
	// such a command since the run before; when a server's port was last
	// released for a start; when a task's latest run began after one that
	// was done; the world's event number of the latest command naming a
	// server, directly, in a bulk request or as a prerequisite of one it
	// named.
	named     map[string]int
	commanded map[string]bool
	indirect  map[string]bool
	released  map[string]time.Time
	rerun     map[string]time.Time
}

func newChain(t *rapid.T, floor *chainFloor) *chain {
	root, err := os.MkdirTemp("", "model-chain-*")
	if err != nil {
		t.Fatal(err)
	}
	c := &chain{
		w: newFakeWorld(), root: root, ports: map[string]int{}, byPort: map[int]string{}, restart: map[string]string{},
		calls: &sync.WaitGroup{}, floor: floor, waits: chainWaits,
		named: map[string]int{}, commanded: map[string]bool{}, indirect: map[string]bool{}, released: map[string]time.Time{}, rerun: map[string]time.Time{},
	}
	policies := []string{config.RestartNo, config.RestartOnFailure, config.RestartAlways}
	for _, n := range chainNodes {
		if err := os.MkdirAll(c.dir(n.name), 0o700); err != nil {
			t.Fatal(err)
		}
		if n.task {
			c.restart[n.name] = rapid.SampledFrom(policies[:2]).Draw(t, n.name+" restart")
			continue
		}
		c.restart[n.name] = rapid.SampledFrom(policies).Draw(t, n.name+" restart")
		port := chainPort(t, c.byPort)
		c.ports[n.name], c.byPort[port] = port, n.name
		c.w.ports[c.dir(n.name)] = port
	}
	c.disruption = rapid.IntRange(0, 3).Draw(t, "disruption")
	c.w.onSpawn = c.spawned
	c.s = c.newSupervisor(c.config())
	return c
}

// chainPort returns a port no other server of the chain has and nothing
// listens on, on 127.0.0.1 or ::1, both of which readiness probes try: a
// stranger answering there would make a server that does not listen look
// ready.
func chainPort(t modelTB, taken map[int]string) int {
	for range 100 {
		port := freeModelPort(t)
		if _, ok := taken[port]; ok {
			continue
		}
		l, err := net.Listen("tcp", fmt.Sprintf("[::1]:%d", port))
		if errors.Is(err, syscall.EADDRINUSE) {
			continue
		}
		if err == nil {
			_ = l.Close()
		}
		return port // also on a machine without ::1, where nothing answers there
	}
	t.Fatal("no free port on both loopback addresses")
	return 0
}

func (c *chain) dir(name string) string { return filepath.Join(c.root, name) }

func (c *chain) config() *config.Config {
	cfg := &config.Config{Shell: "sh"}
	for _, n := range chainNodes {
		sv := config.Server{
			Name: n.name, Cmd: "fake", Dir: c.dir(n.name), Port: c.ports[n.name], Enabled: true, Oneshot: n.task,
			Restart: c.restart[n.name], Stop: time.Hour, DependsOn: n.deps,
		}
		if !n.task {
			sv.ReadyAfter = time.Nanosecond
		}
		cfg.Servers = append(cfg.Servers, sv)
	}
	return cfg
}

func (c *chain) newSupervisor(cfg *config.Config) *Supervisor {
	return newModelSupervisor(c.w, c.daemon, cfg, filepath.Join(c.root, "state"), c.release)
}

// release is the port release a start of a server with a port runs once
// its dependencies are ready, just before its launch.
func (c *chain) release(port int) {
	c.w.mu.Lock()
	defer c.w.mu.Unlock()
	if name, ok := c.byPort[port]; ok {
		c.released[name] = time.Now()
	}
}

// latestLocked is the latest process started for name, or nil.
func (c *chain) latestLocked(name string) *fakeProc {
	var latest *fakeProc
	for _, p := range c.w.procs {
		if p.dir == c.dir(name) && (latest == nil || p.pid > latest.pid) {
			latest = p
		}
	}
	return latest
}

// readyLocked reports whether name is ready in the fake world: a server's
// leader alive and listening, a task's latest run ended with code 0.
func (c *chain) readyLocked(name string) bool {
	if chainNodeOf(name).task {
		p := c.latestLocked(name)
		return p != nil && !p.leader && !p.orphan && p.code == 0
	}
	p := c.w.liveLocked(c.dir(name))
	return p != nil && p.ln != nil
}

// unreadyAtLocked is when name last stopped being ready: a server's
// listener closed, a task run again after a run that was done.
func (c *chain) unreadyAtLocked(name string) time.Time {
	if chainNodeOf(name).task {
		return c.rerun[name]
	}
	return c.w.unlistened[c.dir(name)]
}

// spawned checks a process about to start in dir (see TestModelChain),
// under w.mu, and keeps what later checks and the floor need.
func (c *chain) spawned(dir string) string {
	if filepath.Dir(dir) != c.root {
		return ""
	}
	name := filepath.Base(dir)
	n := chainNodeOf(name)
	now := time.Now()
	var bad []string
	if p := c.w.liveGroupLocked(dir); p != nil {
		bad = append(bad, fmt.Sprintf("%s started a second process group while the group of pid %d lives", name, p.pid))
	}
	// An automatic restart: the server's latest event is its own leader's
	// exit, with no command naming it since. It is checked as any start,
	// but does not count towards the floor, which is about chains a
	// command started.
	automatic := false
	if prev := c.latestLocked(name); prev != nil && !prev.leader && prev.exitEvent > c.named[name] {
		automatic = true
	}
	for _, d := range n.deps {
		if c.readyLocked(d) {
			continue
		}
		mark := now
		if at := c.released[name]; !n.task && !at.IsZero() {
			mark = at
		}
		mark = mark.Add(-chainSlack)
		if at := c.unreadyAtLocked(d); !at.IsZero() && !at.Before(mark) {
			continue
		}
		why := c.describeLocked(d)
		if at := c.unreadyAtLocked(d); !at.IsZero() {
			why += fmt.Sprintf("; not ready since %s before the launch", now.Sub(at).Round(time.Millisecond))
		}
		bad = append(bad, fmt.Sprintf("%s started while its prerequisite %s was not ready (%s)", name, d, why))
	}
	if len(bad) == 0 && !automatic {
		c.floor.mu.Lock()
		if name == chainDeepest {
			c.floor.deepest++
		}
		for _, d := range n.deps {
			for _, two := range chainNodeOf(d).deps {
				if c.latestLocked(two) != nil && c.indirect[two] {
					c.floor.indirect++
				}
			}
		}
		c.floor.mu.Unlock()
	}
	if n.task && c.readyLocked(name) {
		c.rerun[name] = now
	}
	c.indirect[name] = !c.commanded[name]
	c.commanded[name] = false
	return strings.Join(bad, "; ")
}

func (c *chain) describeLocked(name string) string {
	p := c.latestLocked(name)
	switch {
	case p == nil:
		return "never started"
	case p.leader && p.ln == nil && !chainNodeOf(name).task:
		return fmt.Sprintf("pid %d runs, not listening", p.pid)
	case p.leader:
		return fmt.Sprintf("pid %d runs", p.pid)
	default:
		return fmt.Sprintf("pid %d exited with code %d", p.pid, p.code)
	}
}

// drawLive draws a live leader (one that listens, with listening), or skips
// the step.
func (c *chain) drawLive(t *rapid.T, listening bool) *fakeProc {
	c.w.mu.Lock()
	var ps []*fakeProc
	for _, name := range chainNames() {
		if p := c.w.liveLocked(c.dir(name)); p != nil && (!listening || p.ln != nil) {
			ps = append(ps, p)
		}
	}
	c.w.mu.Unlock()
	if len(ps) == 0 {
		t.Skip("nothing to act on")
	}
	return rapid.SampledFrom(ps).Draw(t, "process")
}

// nameLocked records a command naming names, as the latest event of each
// and of everything each depends on, which a start of it starts too.
func (c *chain) nameLocked(names []string) {
	event := c.w.nextLocked()
	var mark func(string)
	mark = func(name string) {
		c.named[name] = event
		for _, d := range chainNodeOf(name).deps {
			mark(d)
		}
	}
	for _, n := range names {
		mark(n)
	}
}

// command starts, stops or restarts one server, or several at once as the
// bulk request does (starts in parallel with one request time, stops in
// parallel, restarts together; also every server, as --all), without
// waiting for it.
func (c *chain) command(t *rapid.T, verb string) {
	names := []string{rapid.SampledFrom(chainNames()).Draw(t, "server")}
	bulk := rapid.Bool().Draw(t, "bulk")
	if bulk {
		names = rapid.SliceOfNDistinct(rapid.SampledFrom(chainNames()), 1, len(chainNodes), rapid.ID[string]).Draw(t, "servers")
	}
	c.w.mu.Lock()
	c.nameLocked(names)
	if verb != "stop" {
		for _, n := range names {
			c.commanded[n] = true
		}
	}
	c.w.mu.Unlock()
	s := c.s
	c.calls.Go(func() {
		switch {
		case verb == "restart" && bulk:
			s.RestartTogether(names, StartOptions{Since: time.Now()})
		case verb == "restart":
			_ = s.Restart(names[0], StartOptions{})
		case bulk:
			since := time.Now()
			var wg sync.WaitGroup
			for _, n := range names {
				if verb == "start" {
					wg.Go(func() { _ = s.Start(n, StartOptions{Since: since}) })
				} else {
					wg.Go(func() { _ = s.Stop(n) })
				}
			}
			wg.Wait()
		case verb == "start":
			_ = s.Start(names[0], StartOptions{})
		default:
			_ = s.Stop(names[0])
		}
	})
}

// fault happens to the chain's processes: a leader exits with code 0 or 1,
// a live server stops listening, or a server's next process never
// listens.
func (c *chain) fault(t *rapid.T) {
	switch rapid.SampledFrom([]string{"exit", "unlisten", "deaf"}).Draw(t, "fault") {
	case "exit":
		p := c.drawLive(t, false)
		code := rapid.SampledFrom([]int{0, 1}).Draw(t, "code")
		c.w.mu.Lock()
		c.w.exitLocked(p, code, true)
		c.w.mu.Unlock()
	case "unlisten":
		p := c.drawLive(t, true)
		c.w.mu.Lock()
		c.w.unlistenLocked(p)
		c.w.mu.Unlock()
	default:
		name := rapid.SampledFrom(chainServers()).Draw(t, "server")
		c.w.mu.Lock()
		c.w.deaf[c.dir(name)] = true
		c.w.mu.Unlock()
	}
}

// up starts name, as `up` does, and lets real time pass until it has
// launched, ending the task's runs with code 0 as they come, at most for
// a few seconds.
func (c *chain) up(name string) {
	c.w.mu.Lock()
	c.nameLocked([]string{name})
	c.commanded[name] = true
	c.w.mu.Unlock()
	if err := c.s.Start(name, StartOptions{}); err != nil {
		return
	}
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		c.w.mu.Lock()
		if p := c.w.liveLocked(c.dir("migrate")); p != nil {
			c.w.exitLocked(p, 0, true)
		}
		launched := c.w.launches[c.dir(name)] > 0
		c.w.mu.Unlock()
		if launched {
			return
		}
	}
}

// waitSpawn waits until the fake system starts a process, at most for d
// and for what is left of the run's waits.
func (c *chain) waitSpawn(d time.Duration) {
	launches := func() int {
		c.w.mu.Lock()
		defer c.w.mu.Unlock()
		n := 0
		for _, l := range c.w.launches {
			n += l
		}
		return n
	}
	// Only a server starting or stopping can launch a process before the
	// clock advances.
	busy := func() bool {
		return slices.ContainsFunc(c.s.Snapshot(0), func(v View) bool { return v.Status == Starting || v.Status == Stopping })
	}
	d = min(d, c.waits)
	start, before := time.Now(), launches()
	defer func() { c.waits -= time.Since(start) }()
	for deadline := start.Add(d); time.Now().Before(deadline) && launches() == before && busy(); {
		time.Sleep(5 * time.Millisecond)
	}
}

// tick advances the clock by d, firing every timer due by then in order,
// each once the supervisor is briefly quiet after the one before.
func (c *chain) tick(d time.Duration) {
	until := c.w.clock().Add(d)
	for {
		tm := c.w.nextTimer(until)
		if tm == nil {
			break
		}
		go tm.f()
		quiet(c.s, 5*time.Millisecond)
	}
	c.w.mu.Lock()
	c.w.now = until
	c.w.mu.Unlock()
}

// upgrade replaces the daemon in place, unless it refuses (a stop under
// way).
func (c *chain) upgrade() {
	hs, ok := handOver(c.s)
	if !ok {
		return
	}
	c.daemon = c.w.handoff()
	c.replaced = append(c.replaced, c.s)
	c.calls = &sync.WaitGroup{} // the replaced daemon's calls end with it
	c.s = c.newSupervisor(c.s.Config())
	c.s.Adopt(hs)
	c.s.Recover(true)
}

// check fails the run at the first broken invariant.
func (c *chain) check(t *rapid.T) {
	c.w.mu.Lock()
	v := slices.Clone(c.w.violations)
	c.w.mu.Unlock()
	if len(v) > 0 {
		t.Fatalf("invariant broken: %s", strings.Join(v, "; "))
	}
}

// releaseAllLocked ends every process at once.
func (c *chain) releaseAllLocked() {
	for _, p := range c.w.procs {
		p.slow, p.orphan = false, false
		c.w.exitLocked(p, 137, true)
		c.w.reapableLocked(p)
		c.w.closeIfGoneLocked(p)
	}
}

// cleanup refuses further starts, stops every server of the current daemon
// (which ends the dependency chains it waits in) and ends every process, so
// nothing outlives the run.
func (c *chain) cleanup() {
	c.w.mu.Lock()
	c.w.over = true
	c.releaseAllLocked()
	c.w.mu.Unlock()
	s := c.s
	var stops sync.WaitGroup
	for _, n := range chainNames() {
		stops.Go(func() { _ = s.Stop(n) })
	}
	stops.Wait()
	c.calls.Wait()
	c.w.mu.Lock()
	c.releaseAllLocked()
	c.w.mu.Unlock()
	for _, s := range append(c.replaced, c.s) {
		retireDaemon(s)
	}
	_ = os.RemoveAll(c.root)
}

// stoppedPrerequisite brings the chain up, stops api and ends web's leader
// on its own, so web's automatic restart (restart = "always") comes due
// while its prerequisite api is stopped; it returns web's launches so far.
func stoppedPrerequisite(t *rapid.T, c *chain) int {
	for _, n := range chainNodes {
		c.restart[n.name] = config.RestartNo
	}
	c.restart["web"] = config.RestartAlways
	c.s.Apply(c.config())
	c.up("web")
	if err := c.s.Stop("api"); err != nil {
		t.Fatal(err)
	}
	c.w.mu.Lock()
	before := c.w.launches[c.dir("web")]
	c.w.exitLocked(c.w.liveLocked(c.dir("web")), 0, true)
	c.w.mu.Unlock()
	chainPoll(t, "web's restart to be pending", func() bool { return viewOf(c.s, "web").RestartPending })
	c.tick(5 * time.Second)
	chainPoll(t, "web to wait for api", func() bool { return viewOf(c.s, "web").Note == "waiting for api, cache" })
	return before
}

// chainPoll waits up to 5 s of real time for ok.
func chainPoll(t *rapid.T, what string, ok func() bool) {
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// launchesOf returns how many processes the fake system started for name.
func (c *chain) launchesOf(name string) int {
	c.w.mu.Lock()
	defer c.w.mu.Unlock()
	return c.w.launches[c.dir(name)]
}

// An automatic restart launches only once its prerequisites are ready, as
// any start does, and never starts a stopped one itself: web waits for api,
// which stays stopped, and once the start deadline passes it gives up,
// crashed with a note that names api.
func TestAutomaticRestartWaitsForItsPrerequisite(t *testing.T) {
	defer modelRun(1, 1)()
	rapid.Check(t, func(t *rapid.T) {
		c := newChain(t, &chainFloor{})
		defer c.cleanup()
		before := stoppedPrerequisite(t, c)
		time.Sleep(200 * time.Millisecond)
		if v := viewOf(c.s, "web"); v.Status != Starting || c.launchesOf("web") != before {
			t.Fatalf("web restarted while its prerequisite api was stopped: %+v", v)
		}
		if n := c.launchesOf("api"); n != 1 {
			t.Fatalf("api was started %d times: the restart of web started it", n)
		}
		c.tick(dependencyWait)
		chainPoll(t, "web to give up", func() bool { return viewOf(c.s, "web").Status == Crashed })
		v := viewOf(c.s, "web")
		if want := "dependency api did not become ready: api: not ready after 3m0s: stopped"; v.Note != want {
			t.Fatalf("web's note is %q, want %q", v.Note, want)
		}
		if c.launchesOf("web") != before || c.launchesOf("api") != 1 {
			t.Fatal("a server started after the restart gave up")
		}
		c.check(t)
	})
}

// A Stop of a server whose automatic restart waits for a prerequisite ends
// the wait: the server stays stopped when the start deadline passes.
func TestStopEndsAnAutomaticRestartsWait(t *testing.T) {
	defer modelRun(1, 1)()
	rapid.Check(t, func(t *rapid.T) {
		c := newChain(t, &chainFloor{})
		defer c.cleanup()
		before := stoppedPrerequisite(t, c)
		if err := c.s.Stop("web"); err != nil {
			t.Fatal(err)
		}
		c.tick(dependencyWait)
		time.Sleep(200 * time.Millisecond)
		if v := viewOf(c.s, "web"); v.Status != Stopped || v.Note != "" || c.launchesOf("web") != before {
			t.Fatalf("web after its Stop during the wait: %+v", v)
		}
		c.check(t)
	})
}

// A leader that survives SIGKILL does not hold its Stop or Restart
// forever: once killWait has passed after the SIGKILL, it fails with the
// process group's id, and the server shows Stopping with that note until
// the group ends. Meanwhile it offers Stop, which ends the group again,
// and a Start is refused naming the group, with no start to follow. Then
// it is stopped: nothing starts next to the group, so a restart's start
// is dropped.
func TestStopReportsAGroupThatSurvivesKill(t *testing.T) {
	defer modelRun(1, 1)()
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%v", restart), func(t *testing.T) { stopStuckGroup(t, restart) })
	}
}

func stopStuckGroup(t *testing.T, restart bool) {
	rapid.Check(t, func(t *rapid.T) {
		c := newChain(t, &chainFloor{})
		defer c.cleanup()
		c.up("cache")
		c.w.mu.Lock()
		p := c.w.liveLocked(c.dir("cache"))
		p.stuck = true
		c.w.mu.Unlock()
		stopped := make(chan error, 1)
		go func() {
			if restart {
				stopped <- c.s.Restart("cache", StartOptions{})
			} else {
				stopped <- c.s.Stop("cache")
			}
		}()
		var err error
	wait:
		for range 50 {
			c.tick(time.Hour) // the grace period, SIGTERM's 3 s, then killWait
			select {
			case err = <-stopped:
				break wait
			case <-time.After(20 * time.Millisecond):
			}
		}
		want := groupSurvivedError{pgid: p.pid}.Error()
		if err == nil || err.Error() != want {
			t.Fatalf("Stop returned %v, want %q", err, want)
		}
		if v := viewOf(c.s, "cache"); v.Status != Stopping || v.Note != want || v.PID != p.pid || !v.CanStop() || v.CanStart() {
			t.Fatalf("cache after the Stop gave up: %+v, canStop %v, canStart %v", v, v.CanStop(), v.CanStart())
		}
		if err := c.s.Start("cache", StartOptions{}); err == nil || err.Error() != want {
			t.Fatalf("Start next to the group returned %v, want %q", err, want)
		}
		if v := viewOf(c.s, "cache"); v.StartFollows || !v.CanStop() {
			t.Fatalf("cache after a refused Start: %+v", v)
		}
		go func() { stopped <- c.s.Stop("cache") }()
		err = nil
	again:
		for range 50 {
			c.tick(time.Hour)
			select {
			case err = <-stopped:
				break again
			case <-time.After(20 * time.Millisecond):
			}
		}
		if err == nil || err.Error() != want {
			t.Fatalf("a second Stop returned %v, want %q", err, want)
		}
		c.w.mu.Lock()
		p.stuck = false
		c.w.exitLocked(p, 137, true)
		c.w.mu.Unlock()
		chainPoll(t, "cache to stop", func() bool { v := viewOf(c.s, "cache"); return v.Status == Stopped && v.Note == "" })
		time.Sleep(200 * time.Millisecond)
		if v := viewOf(c.s, "cache"); v.Status != Stopped || c.launchesOf("cache") != 1 {
			t.Fatalf("cache after its group ended: %+v, %d launches", v, c.launchesOf("cache"))
		}
	})
}
