package supervisor

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/padmk/portside/internal/config"
)

// TestModelDependencies drives a server that depends on a task (a
// migration) through starts, the task's exits, starts held in their
// preflight, upgrades in place and stops, and checks what a dependency
// promises: the task runs once for every start that needs it (never again
// for a start it already served, also across an upgrade), the server
// starts once the task succeeded and not when it failed.
func TestModelDependencies(t *testing.T) {
	modelChecks()
	rapid.Check(t, func(t *rapid.T) {
		d := newDepsHarness(t)
		defer d.cleanup()
		t.Repeat(logSteps(map[string]func(*rapid.T){
			"StartWeb": func(t *rapid.T) {
				s := d.s
				d.calls.Go(func() { _ = s.Start(depsServer, StartOptions{}) })
				d.m.startWeb()
				d.settle(t)
			},
			"StopWeb": func(t *rapid.T) {
				s := d.s
				d.calls.Go(func() { _ = s.Stop(depsServer) })
				d.m.web = webDown
				d.settle(t)
			},
			// The next start of the server waits in its preflight until
			// PassPreflight.
			"HoldPreflight": func(t *rapid.T) {
				if d.gate.isClosed() || d.m.web == webPreflight {
					t.Skip("already held")
				}
				d.gate.close(d.daemon)
				d.m.held = true
				d.settle(t)
			},
			"PassPreflight": func(t *rapid.T) {
				if !d.gate.isClosed() {
					t.Skip("nothing held")
				}
				d.gate.open(false)
				d.m.held = false
				if d.m.web == webPreflight {
					d.m.webUp()
				}
				d.settle(t)
			},
			"TaskExit": func(t *rapid.T) {
				p := d.liveIn(d.taskDir)
				if p == nil {
					t.Skip("the task does not run")
				}
				code := rapid.SampledFrom([]int{0, 1}).Draw(t, "code")
				arrives := code == 0 && d.m.web == webWaiting && d.m.held
				d.w.mu.Lock()
				d.w.exitLocked(p, code, true)
				d.w.mu.Unlock()
				if arrives {
					d.gate.await(t)
				}
				d.m.taskExit(code)
				d.settle(t)
			},
			"Upgrade": func(t *rapid.T) {
				if !d.upgrade() {
					if d.m.web != webPreflight {
						t.Fatalf("PrepareHandoff refused with the server %s", d.m.web)
					}
					d.settle(t)
					return
				}
				if d.m.web == webPreflight {
					t.Fatal("PrepareHandoff went ahead while the server's start was in its preflight")
				}
				d.m.upgrade()
				d.settle(t)
			},
		}))
	})
}

const (
	depsTask   = "migrate"
	depsServer = "web"
)

type webPhase int

const (
	webDown      webPhase = iota
	webWaiting            // waiting for the task's run
	webPreflight          // the task is done; the server's start waits in its preflight
	webUp
)

func (p webPhase) String() string { return [...]string{"down", "waiting", "preflight", "up"}[p] }

// depsModel is the reference for a server that depends on a task.
type depsModel struct {
	taskRunning bool
	web         webPhase
	held        bool // the gate holds the server's next start in its preflight
	taskRuns    int
	webRuns     int
}

func (m *depsModel) webUp() {
	m.web = webUp
	m.webRuns++
}

// startWeb: a start of the server needs a run of the task from after it
// was asked for, unless one is under way.
func (m *depsModel) startWeb() {
	if m.web != webDown {
		return
	}
	m.web = webWaiting
	if !m.taskRunning {
		m.taskRunning = true
		m.taskRuns++
	}
}

func (m *depsModel) taskExit(code int) {
	m.taskRunning = false
	if m.web != webWaiting {
		return
	}
	switch {
	case code != 0:
		m.web = webDown
	case m.held:
		m.web = webPreflight
	default:
		m.webUp()
	}
}

// upgrade: the task's run and a running server are adopted, and a start
// waiting for the task goes on in the new daemon, which holds no
// preflight; the task run that served it serves it still. A start in its
// preflight defers the upgrade.
func (m *depsModel) upgrade() {
	m.held = false
}

type depsHarness struct {
	w               *fakeWorld
	s               *Supervisor
	m               depsModel
	root, stateDir  string
	taskDir, webDir string
	task            string // the task's name
	port, daemon    int
	gate            *preflightGate
	calls           *sync.WaitGroup
	replaced        []*Supervisor
	lastObserved    string
}

func newDepsHarness(t modelTB) *depsHarness {
	root, err := os.MkdirTemp("", "model-deps-*")
	if err != nil {
		t.Fatal(err)
	}
	d := &depsHarness{
		w: newFakeWorld(), root: root, stateDir: filepath.Join(root, "state"),
		taskDir: filepath.Join(root, "task"), webDir: filepath.Join(root, "web"),
		port: freeModelPort(t), gate: newPreflightGate(), calls: &sync.WaitGroup{}, task: depsTask,
	}
	for _, dir := range []string{d.taskDir, d.webDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	d.s = d.newSupervisor(d.config())
	return d
}

func (d *depsHarness) config() *config.Config {
	return &config.Config{Shell: "sh", Servers: []config.Server{
		{Name: d.task, Cmd: "fake", Dir: d.taskDir, Enabled: true, Oneshot: true, Restart: config.RestartNo, Stop: time.Hour},
		{Name: depsServer, Cmd: "fake", Dir: d.webDir, Port: d.port, Enabled: true, Restart: config.RestartNo, Stop: time.Hour,
			ReadyAfter: time.Nanosecond, DependsOn: []string{d.task}},
	}}
}

func (d *depsHarness) newSupervisor(cfg *config.Config) *Supervisor {
	return newModelSupervisor(d.w, d.daemon, cfg, d.stateDir, d.gate.hook(d.daemon))
}

func (d *depsHarness) liveIn(dir string) *fakeProc {
	d.w.mu.Lock()
	defer d.w.mu.Unlock()
	return d.w.liveLocked(dir)
}

func (d *depsHarness) mismatch() string {
	d.s.mu.Lock()
	web := d.s.procs[depsServer]
	pid, want, status := web.livePID(), web.wanted(), web.status()
	d.s.mu.Unlock()
	d.w.mu.Lock()
	taskRuns, webRuns := d.w.launches[d.taskDir], d.w.launches[d.webDir]
	taskLive, webLive := d.w.liveLocked(d.taskDir) != nil, d.w.liveLocked(d.webDir) != nil
	d.w.mu.Unlock()
	d.lastObserved = fmt.Sprintf("task runs %d (live %v), server runs %d (live %v, pid %d, want %v, %s)",
		taskRuns, taskLive, webRuns, webLive, pid, want, status)
	m := d.m
	var diffs []string
	if taskRuns != m.taskRuns || webRuns != m.webRuns {
		diffs = append(diffs, fmt.Sprintf("want task runs %d, server runs %d", m.taskRuns, m.webRuns))
	}
	if taskLive != m.taskRunning {
		diffs = append(diffs, fmt.Sprintf("task running %v, want %v", taskLive, m.taskRunning))
	}
	switch m.web {
	case webUp:
		if pid == 0 || !webLive {
			diffs = append(diffs, "server not running")
		}
	case webWaiting, webPreflight:
		if pid != 0 || !want {
			diffs = append(diffs, "server not waiting to start")
		}
	case webDown:
		// Down and not wanted: a failed start is not started again, also
		// not by the next daemon after an upgrade in place.
		if pid != 0 || webLive || want || (status != Stopped && status != Crashed) {
			diffs = append(diffs, "server not down")
		}
	}
	return strings.Join(diffs, "; ")
}

func (d *depsHarness) settle(t modelTB) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if d.mismatch() == "" {
			quiet(d.s, 30*time.Millisecond)
			if d.mismatch() == "" {
				break
			}
			continue
		}
		if time.Now().After(deadline) {
			t.Fatalf("model: server %s, task running %v; supervisor: %s: %s", d.m.web, d.m.taskRunning, d.lastObserved, d.mismatch())
		}
		time.Sleep(2 * time.Millisecond)
	}
	d.w.mu.Lock()
	v := slices.Clone(d.w.violations)
	d.w.mu.Unlock()
	if len(v) > 0 {
		t.Fatalf("invariant broken: %s", strings.Join(v, "; "))
	}
}

func (d *depsHarness) upgrade() bool {
	hs, ok := handOver(d.s)
	if !ok {
		return false
	}
	d.gate.open(true)
	d.daemon = d.w.handoff()
	d.replaced = append(d.replaced, d.s)
	d.calls = &sync.WaitGroup{}
	d.s = d.newSupervisor(d.s.Config())
	d.s.Adopt(hs)
	d.s.Recover(true)
	return true
}

func (d *depsHarness) cleanup() {
	d.w.mu.Lock()
	for _, p := range d.w.procs {
		p.slow, p.orphan = false, false
		d.w.exitLocked(p, 137, true)
		d.w.reapableLocked(p)
		d.w.closeIfGoneLocked(p)
	}
	d.w.mu.Unlock()
	d.gate.open(false)
	_ = d.s.Stop(depsServer)
	d.calls.Wait()
	for _, s := range append(d.replaced, d.s) {
		retireDaemon(s)
	}
	_ = os.RemoveAll(d.root)
}

// quiet waits until s has reported no change for d, at most a few seconds.
func quiet(s *Supervisor, d time.Duration) {
	ch := s.Subscribe()
	defer s.Unsubscribe(ch)
	limit := time.After(3 * time.Second)
	for {
		select {
		case <-ch:
		case <-time.After(d):
			return
		case <-limit:
			return
		}
	}
}

// An upgrade in place goes on with the start request the previous daemon
// was serving: a task whose run serves it does not run again, both when
// the run is handed over and succeeds in the new daemon, and when it
// failed before the upgrade and so did the dependent's start.
func TestUpgradeDoesNotRunAServedTaskAgain(t *testing.T) {
	for _, code := range []int{0, 1} {
		t.Run(fmt.Sprintf("code %d", code), func(t *testing.T) {
			d := newDepsHarness(t)
			defer d.cleanup()
			if err := d.s.Start(depsServer, StartOptions{}); err != nil {
				t.Fatal(err)
			}
			waitFor(t, "the task's run", func() bool { return d.liveIn(d.taskDir) != nil })
			p := d.liveIn(d.taskDir)
			exit := func() {
				d.w.mu.Lock()
				d.w.exitLocked(p, code, true)
				d.w.mu.Unlock()
			}
			if code == 1 {
				exit()
				waitFor(t, "the failed start", func() bool {
					d.s.mu.Lock()
					defer d.s.mu.Unlock()
					return d.s.procs[depsServer].status() == Crashed
				})
			}
			if !d.upgrade() {
				t.Fatal("PrepareHandoff refused")
			}
			if code == 0 {
				exit() // the run the new daemon took over
			}
			wantWeb := map[int]int{0: 1, 1: 0}[code]
			waitFor(t, "the server's start in the new daemon", func() bool {
				d.w.mu.Lock()
				defer d.w.mu.Unlock()
				return d.w.launches[d.webDir] == wantWeb
			})
			quiet(d.s, 200*time.Millisecond)
			d.w.mu.Lock()
			runs := d.w.launches[d.taskDir]
			d.w.mu.Unlock()
			if runs != 1 {
				t.Errorf("the task ran %d times, want once", runs)
			}
		})
	}
}

// A start in its preflight defers an upgrade in place, naming the server,
// so no start is cut short or carried over half done; once it has
// launched, the upgrade goes ahead and keeps the process.
func TestUpgradeWaitsForAStartInItsPreflight(t *testing.T) {
	d := newDepsHarness(t)
	defer d.cleanup()
	d.gate.close(d.daemon)
	if err := d.s.Start(depsServer, StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the task's run", func() bool { return d.liveIn(d.taskDir) != nil })
	task := d.liveIn(d.taskDir)
	d.w.mu.Lock()
	d.w.exitLocked(task, 0, true)
	d.w.mu.Unlock()
	d.gate.await(t)
	if _, err := d.s.PrepareHandoff(); err == nil || !strings.Contains(err.Error(), depsServer+" is starting") {
		t.Fatalf("PrepareHandoff during the preflight: %v, want it deferred naming %s", err, depsServer)
	}
	d.gate.open(false)
	waitFor(t, "the server's process", func() bool { return d.liveIn(d.webDir) != nil })
	pid := d.liveIn(d.webDir).pid
	waitFor(t, "the end of the preflight", func() bool {
		d.s.mu.Lock()
		defer d.s.mu.Unlock()
		return d.s.procs[depsServer].preflights.Load() == 0
	})
	if !d.upgrade() {
		t.Fatal("PrepareHandoff refused after the launch")
	}
	quiet(d.s, 100*time.Millisecond)
	if p := d.liveIn(d.webDir); p == nil || p.pid != pid {
		t.Fatalf("the server's process after the upgrade: %+v, want pid %d", p, pid)
	}
	d.w.mu.Lock()
	launches := d.w.launches[d.webDir]
	d.w.mu.Unlock()
	if launches != 1 {
		t.Fatalf("the server started %d times, want once", launches)
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A bulk start that finds the server's run ended, before the run is
// recorded or drained, keeps its request time: the dependency task the
// same bulk start ran serves it, so the task does not run again when the
// server starts. With upgrade, the daemon upgrades in place before the
// run is recorded, and the new daemon starts the server for that request.
func TestBulkStartAfterTheRunKeepsItsRequestTime(t *testing.T) {
	for _, upgrade := range []bool{false, true} {
		t.Run(map[bool]string{false: "same daemon", true: "across an upgrade"}[upgrade], func(t *testing.T) {
			d := newDepsHarness(t)
			defer d.cleanup()
			runs := func() (int, int) {
				d.w.mu.Lock()
				defer d.w.mu.Unlock()
				return d.w.launches[d.taskDir], d.w.launches[d.webDir]
			}
			eventually := func(what string, cond func() bool) {
				t.Helper()
				for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(5 * time.Millisecond) {
					if time.Now().After(deadline) {
						task, web := runs()
						t.Fatalf("%s: task runs %d, server runs %d", what, task, web)
					}
				}
			}
			exitLive := func(dir string, code int, release bool) {
				p := d.liveIn(dir)
				if p == nil {
					t.Fatalf("nothing runs in %s", dir)
				}
				d.w.mu.Lock()
				d.w.exitLocked(p, code, release)
				d.w.mu.Unlock()
			}
			if err := d.s.Start(depsServer, StartOptions{}); err != nil {
				t.Fatal(err)
			}
			eventually("the task's first run", func() bool { task, _ := runs(); return task == 1 && d.liveIn(d.taskDir) != nil })
			exitLive(d.taskDir, 0, true)
			eventually("the server's first run", func() bool { _, web := runs(); return web == 1 && d.liveIn(d.webDir) != nil })

			// The server's run ends; its zombie is not reaped yet.
			ended := d.liveIn(d.webDir)
			exitLive(d.webDir, 0, false)
			since := time.Now()
			for _, name := range []string{depsTask, depsServer} {
				if err := d.s.Start(name, StartOptions{Since: since}); err != nil {
					t.Fatal(err)
				}
			}
			eventually("the bulk start's task run", func() bool { task, _ := runs(); return task == 2 && d.liveIn(d.taskDir) != nil })
			exitLive(d.taskDir, 0, true)
			eventually("the task done for the bulk start", func() bool {
				d.s.mu.Lock()
				defer d.s.mu.Unlock()
				return d.s.procs[depsTask].succeeded()
			})
			if upgrade && !d.upgrade() {
				t.Fatal("PrepareHandoff refused")
			}
			d.w.mu.Lock()
			d.w.reapableLocked(ended)
			d.w.mu.Unlock()
			eventually("the server's start for the bulk start", func() bool { _, web := runs(); return web == 2 && d.liveIn(d.webDir) != nil })
			quiet(d.s, 100*time.Millisecond)
			if task, _ := runs(); task != 2 {
				t.Fatalf("the task ran %d times, want 2: the bulk start's run serves the server", task)
			}
		})
	}
}

// An explicit Start of a server whose automatic restart waits for a
// prerequisite the user stopped replaces that wait: it starts the
// prerequisite, as any explicit start does, and then the server.
func TestExplicitStartReplacesAnAutomaticRestartsWait(t *testing.T) {
	var daemons []*Supervisor
	w, cfg, stateDir := fakeServers(t, &daemons,
		config.Server{Name: "db"},
		config.Server{Name: "app", DependsOn: []string{"db"}, Restart: config.RestartOnFailure},
	)
	s := newModelSupervisor(w, 0, cfg, stateDir, nil)
	daemons = append(daemons, s)
	if err := s.Start("app", StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "db and app running", func() bool { return viewOf(s, "db").Status == Running && viewOf(s, "app").Status == Running })
	if err := s.Stop("db"); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	pid := s.procs["app"].livePID()
	s.mu.Unlock()
	w.mu.Lock()
	w.exitLocked(w.procs[pid], 1, true)
	w.mu.Unlock()
	waitFor(t, "app's restart pending", func() bool { return viewOf(s, "app").RestartPending })
	fireDue(w, s, time.Minute)
	waitFor(t, "app waiting for db", func() bool {
		v := viewOf(s, "app")
		return v.Status == Starting && strings.Contains(v.Note, "waiting for db")
	})
	if err := s.Start("app", StartOptions{Since: time.Now()}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "db and app started again", func() bool {
		return launchesIn(w, s, "db") == 2 && launchesIn(w, s, "app") == 2
	})
}

// A server with two direct prerequisites starts only while both are
// ready: one that stops while the start waits for the other, or during
// the server's own preflight, fails the start as a stopped prerequisite
// does, and the server never launches.
func TestStartChecksEveryPrerequisiteRightBeforeTheLaunch(t *testing.T) {
	for _, during := range []string{"the wait for the other", "the preflight"} {
		t.Run(during, func(t *testing.T) {
			var daemons []*Supervisor
			w, cfg, stateDir := fakeServers(t, &daemons,
				config.Server{Name: "db"},
				config.Server{Name: "cache"},
				config.Server{Name: "app", DependsOn: []string{"db", "cache"}, Port: freeModelPort(t)},
			)
			preflight, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			s := newModelSupervisor(w, 0, cfg, stateDir, func(int) { once.Do(func() { close(preflight) }); <-release })
			daemons = append(daemons, s)
			defer func() {
				select {
				case <-release:
				default:
					close(release)
				}
			}()
			if err := s.Start("db", StartOptions{}); err != nil {
				t.Fatal(err)
			}
			waitFor(t, "db running", func() bool { return viewOf(s, "db").Status == Running })
			if during == "the wait for the other" {
				s.mu.Lock()
				s.procs["cache"].cfg.ReadyAfter = time.Hour // cache does not become ready by itself
				s.mu.Unlock()
				close(release)
			}
			if err := s.Start("app", StartOptions{}); err != nil {
				t.Fatal(err)
			}
			if during == "the preflight" {
				<-preflight
			} else {
				waitFor(t, "cache started", func() bool { return viewOf(s, "cache").PID != 0 })
			}
			if err := s.Stop("db"); err != nil {
				t.Fatal(err)
			}
			if during == "the preflight" {
				close(release)
			} else {
				s.mu.Lock()
				s.procs["cache"].running.ReadyAfter = 0
				s.mu.Unlock()
			}
			waitFor(t, "app's start to fail", func() bool { return viewOf(s, "app").Status == Crashed })
			if v, n := viewOf(s, "app"), launchesIn(w, s, "app"); n != 0 || !strings.Contains(v.Note, "dependency db") {
				t.Fatalf("app after db stopped during %s: %d launches, note %q", during, n, v.Note)
			}
		})
	}
}

// The reservation of a dependency checks, under the lock that reserves
// it, that the start needing it is still under way: once a Stop of the
// dependent (or the daemon's end) came first, the dependency is not
// started.
func TestDependencyIsNotReservedForAWithdrawnStart(t *testing.T) {
	var daemons []*Supervisor
	w, cfg, stateDir := fakeServers(t, &daemons,
		config.Server{Name: "db"},
		config.Server{Name: "app", DependsOn: []string{"db"}},
	)
	s := newModelSupervisor(w, 0, cfg, stateDir, nil)
	daemons = append(daemons, s)
	s.mu.Lock()
	app, db := s.procs["app"], s.procs["db"]
	s.transitionLocked(app, evRequest{req: startRequest{trigger: triggerStart}})
	token := app.startSeq
	s.mu.Unlock()
	if err := s.Stop("app"); err != nil {
		t.Fatal(err)
	}
	if dep := s.reserveDependency(app, token, db, time.Now()); !dep.withdrawn {
		t.Fatalf("reserved %+v for a stopped start", dep)
	}
	if v := viewOf(s, "db"); v.Wanted || v.Status != Stopped {
		t.Fatalf("db after a reservation for a stopped start: %s, wanted %v", v.Status, v.Wanted)
	}
}

// A start that a Stop replaced while it was in its preflight holds no
// upgrade in place up, also once a newer start of the server waits for
// its task: the replaced one launches nothing.
func TestReplacedStartInItsPreflightDoesNotHoldAnUpgradeUp(t *testing.T) {
	d := newDepsHarness(t)
	defer d.cleanup()
	d.gate.close(d.daemon)
	if err := d.s.Start(depsServer, StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the task's run", func() bool { return d.liveIn(d.taskDir) != nil })
	d.w.mu.Lock()
	d.w.exitLocked(d.w.liveLocked(d.taskDir), 0, true)
	d.w.mu.Unlock()
	d.gate.await(t) // the server's start is in its preflight
	if err := d.s.Stop(depsServer); err != nil {
		t.Fatal(err)
	}
	if err := d.s.Start(depsServer, StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the task's second run", func() bool {
		d.w.mu.Lock()
		defer d.w.mu.Unlock()
		return d.w.launches[d.taskDir] == 2
	})
	if _, err := d.s.PrepareHandoff(); err != nil {
		t.Fatalf("PrepareHandoff with only a replaced start in its preflight: %v", err)
	}
	d.s.CancelHandoff()
	d.gate.open(false)
}

// A start reads its prerequisites' definitions under the lock a config
// reload changes them under, also while it checks or waits for one (the
// race detector reports a read outside it).
func TestPrerequisiteChecksDuringAConfigReload(t *testing.T) {
	var daemons []*Supervisor
	w, cfg, stateDir := fakeServers(t, &daemons,
		config.Server{Name: "db"},
		config.Server{Name: "app", DependsOn: []string{"db"}},
	)
	s := newModelSupervisor(w, 0, cfg, stateDir, nil)
	daemons = append(daemons, s)
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-done:
				return
			default:
				s.Apply(&config.Config{Shell: "sh", Restore: true, Servers: slices.Clone(cfg.Servers)})
			}
		}
	})
	defer func() {
		close(done)
		wg.Wait()
	}()
	// db started for app: app's start waits for it and fails as db stops;
	// db running: app's start checks it.
	for _, dbRunning := range []bool{false, true} {
		if dbRunning {
			if err := s.Start("db", StartOptions{}); err != nil {
				t.Fatal(err)
			}
			waitFor(t, "db running", func() bool { return viewOf(s, "db").Status == Running })
		}
		for range 20 {
			_ = s.Start("app", StartOptions{Since: time.Now()})
			time.Sleep(2 * time.Millisecond)
			if !dbRunning {
				_ = s.Stop("db")
			}
			_ = s.Stop("app")
		}
	}
}

// A prerequisite that still runs but whose listener the supervisor saw go
// during the dependent's preflight is not ready at the launch: the start
// checks it again instead of launching next to it.
func TestStartIsNotLaunchedNextToAPrerequisiteThatLostItsListener(t *testing.T) {
	var daemons []*Supervisor
	dbPort, appPort := freeModelPort(t), freeModelPort(t)
	w, cfg, stateDir := fakeServers(t, &daemons,
		config.Server{Name: "db", Port: dbPort},
		config.Server{Name: "app", DependsOn: []string{"db"}, Port: appPort},
	)
	w.ports[cfg.Servers[0].Dir] = dbPort
	w.ports[cfg.Servers[1].Dir] = appPort
	preflight, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	s := newModelSupervisor(w, 0, cfg, stateDir, func(port int) {
		if port == appPort {
			once.Do(func() { close(preflight) })
			<-release
		}
	})
	daemons = append(daemons, s)
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	if err := s.Start("db", StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "db running", func() bool { return viewOf(s, "db").Status == Running })
	if err := s.Start("app", StartOptions{}); err != nil {
		t.Fatal(err)
	}
	<-preflight
	s.mu.Lock()
	pid := s.procs["db"].livePID()
	s.mu.Unlock()
	w.mu.Lock()
	w.unlistenLocked(w.procs[pid])
	w.mu.Unlock()
	waitFor(t, "db's lost listener seen", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return !s.procs["db"].missingSince.IsZero()
	})
	close(release)
	waitFor(t, "app's start to fail", func() bool { return viewOf(s, "app").Status == Crashed })
	if v, n := viewOf(s, "app"), launchesIn(w, s, "app"); n != 0 || !strings.Contains(v.Note, "dependency db") {
		t.Fatalf("app after db lost its listener: %d launches, note %q", n, v.Note)
	}
}
