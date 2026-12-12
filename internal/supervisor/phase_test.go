package supervisor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/padmk/portside/internal/config"
)

// The tests in this file drive one server through a lifecycle on the fake
// system (fakesys_test.go) at the points where two requests or a request
// and an exit meet.

// fakeHarness is a harness for one server with restart policy restart and,
// with port, a port its start releases (which the preflight gate holds).
func fakeHarness(t *testing.T, restart string, port bool) *harness {
	h := newHarness(t)
	h.name = modelServer
	h.m.restart = restart
	if port {
		h.port = freeModelPort(t)
	}
	h.s = h.newSupervisor(h.config())
	t.Cleanup(h.cleanup)
	return h
}

// state returns the server's status, whether it is wanted and whether an
// automatic start is due.
func (h *harness) state() (Status, bool, bool) {
	h.s.mu.Lock()
	defer h.s.mu.Unlock()
	p := h.s.procs[h.name]
	if p == nil {
		return "", false, false
	}
	return p.status(), p.wanted(), p.pending() != nil
}

// exitLive ends the live leader with code, reapable at once.
func (h *harness) exitLive(t *testing.T, code int) *fakeProc {
	t.Helper()
	p := h.live()
	if p == nil {
		t.Fatal("no live process")
	}
	h.w.mu.Lock()
	h.w.exitLocked(p, code, true)
	h.w.mu.Unlock()
	return p
}

func (h *harness) launches() int {
	h.w.mu.Lock()
	defer h.w.mu.Unlock()
	return h.w.launches[h.dir]
}

// A Stop asked for while a Restart waits for a slow process to exit wins:
// the server stays stopped.
func TestStopDuringRestartWins(t *testing.T) {
	h := fakeHarness(t, config.RestartNo, false)
	if err := h.s.Start(h.name, StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "running", func() bool { return h.live() != nil })
	p := h.live()
	h.w.mu.Lock()
	p.slow = true
	h.w.mu.Unlock()
	h.call(func() { _ = h.s.Restart(h.name, StartOptions{}) })
	waitFor(t, "stopping", func() bool { st, _, _ := h.state(); return st == Stopping })
	h.call(func() { _ = h.s.Stop(h.name) })
	time.Sleep(50 * time.Millisecond) // the Stop waits for the same end
	h.w.mu.Lock()
	h.w.exitLocked(p, 130, true)
	h.w.mu.Unlock()
	h.calls.Wait()
	h.quiet(50 * time.Millisecond)
	st, want, _ := h.state()
	if n := h.launches(); n != 1 || st != Stopped || want {
		t.Fatalf("after Restart then Stop: status %s, want %v, launches %d; expected stopped, 1 launch", st, want, n)
	}
}

// A Start asked for while a Restart waits for the process to exit still
// starts the server once, after it has exited.
func TestStartDuringRestartStartsOnce(t *testing.T) {
	h := fakeHarness(t, config.RestartNo, false)
	if err := h.s.Start(h.name, StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "running", func() bool { return h.live() != nil })
	p := h.live()
	h.w.mu.Lock()
	p.slow = true
	h.w.mu.Unlock()
	h.call(func() { _ = h.s.Restart(h.name, StartOptions{}) })
	waitFor(t, "stopping", func() bool { st, _, _ := h.state(); return st == Stopping })
	if err := h.s.Start(h.name, StartOptions{}); err != nil {
		t.Fatal(err)
	}
	h.w.mu.Lock()
	h.w.exitLocked(p, 130, true)
	h.w.mu.Unlock()
	h.calls.Wait()
	waitFor(t, "relaunch", func() bool { return h.live() != nil })
	h.quiet(50 * time.Millisecond)
	if n := h.launches(); n != 2 {
		t.Fatalf("%d launches, want 2", n)
	}
}

// An automatic restart waits for the crashed run's group to end: an orphan
// that ignores SIGTERM and writes elsewhere than the terminal keeps it
// waiting until the SIGKILL 2 s after the exit.
func TestRestartWaitsForOrphanedGroup(t *testing.T) {
	h := fakeHarness(t, config.RestartOnFailure, false)
	if err := h.s.Start(h.name, StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "running", func() bool { return h.live() != nil })
	old := h.live()
	h.w.mu.Lock()
	old.orphan = true
	h.w.exitLocked(old, 1, true)
	_ = old.tty.Close()
	old.tty = nil
	h.w.mu.Unlock()
	waitFor(t, "restart pending", func() bool { _, _, rp := h.state(); return rp })
	fire := func(d time.Duration) {
		until := h.w.clock().Add(d)
		for tm := h.w.nextTimer(until); tm != nil; tm = h.w.nextTimer(until) {
			go tm.f()
			h.quiet(30 * time.Millisecond)
		}
	}
	fire(1500 * time.Millisecond) // the restart after 1 s, before the SIGKILL
	if n := h.launches(); n != 1 {
		t.Fatalf("the restart launched while pid %d's group (an orphan) still ran", old.pid)
	}
	fire(time.Second)
	waitFor(t, "relaunch", func() bool { return h.launches() == 2 })
	h.w.mu.Lock()
	alive := old.orphan
	h.w.mu.Unlock()
	if alive {
		t.Fatal("the orphan outlived the restart")
	}
}

// An ordinary server's exit with code 0 is not a task's success once the
// config makes it a task.
func TestTaskConfigDoesNotMakeAnExitDone(t *testing.T) {
	h := fakeHarness(t, config.RestartNo, false)
	if err := h.s.Start(h.name, StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "running", func() bool { return h.live() != nil })
	h.exitLive(t, 0)
	waitFor(t, "exited", func() bool { st, _, _ := h.state(); return st == Exited })
	h.m.task = true
	h.s.Apply(h.config())
	if v := viewOf(h.s, h.name); v.Done || v.Display() == DisplayDone {
		t.Fatalf("server never ran as a task, but view says done=%v display=%s", v.Done, v.Display())
	}
	h.s.mu.Lock()
	state := taskStateLocked(h.s.procs[h.name], time.Time{})
	h.s.mu.Unlock()
	if state == taskDone {
		t.Fatal("a dependent would count the ordinary exit as the task done")
	}
}

// listed reports whether the supervisor still lists the server name.
func listed(s *Supervisor, name string) (View, bool) {
	for _, v := range s.Snapshot(19000) {
		if v.Name == name {
			return v, true
		}
	}
	return View{}, false
}

// A server removed from the config while its start is in the preflight
// leaves at once, and the start goes no further.
func TestRemovedDuringPreflightLeaves(t *testing.T) {
	h := fakeHarness(t, config.RestartNo, true)
	h.gate.close(h.daemon)
	h.call(func() { _ = h.s.Start(h.name, StartOptions{}) })
	h.gate.await(t)
	h.s.Apply(&config.Config{Shell: "sh"})
	if v, ok := listed(h.s, h.name); ok {
		t.Fatalf("removed server still listed: status %s removed %v", v.Status, v.Removed)
	}
	h.gate.open(false)
	h.calls.Wait()
	h.quiet(50 * time.Millisecond)
	if n := h.launches(); n != 0 {
		t.Fatalf("the removed server's start launched %d processes", n)
	}
}

// A server removed while it waits for a dependency leaves at once.
func TestRemovedWhileWaitingForDependencyLeaves(t *testing.T) {
	h := newHarness(t)
	h.name = "db"
	h.port = freeModelPort(t)
	webDir := t.TempDir()
	webPort := freeModelPort(t)
	cfgWith := func(web bool) *config.Config {
		c := h.config()
		if web {
			c.Servers = append(c.Servers, config.Server{Name: "web", Cmd: "fake", Dir: webDir, Port: webPort, Enabled: true, Restart: config.RestartNo, Stop: time.Hour, DependsOn: []string{"db"}})
		}
		return c
	}
	h.s = h.newSupervisor(cfgWith(true))
	t.Cleanup(h.cleanup)
	h.gate.close(h.daemon)
	if err := h.s.Start("web", StartOptions{}); err != nil {
		t.Fatal(err)
	}
	h.gate.await(t) // db's preflight
	if v := viewOf(h.s, "web"); v.Status != Starting {
		t.Fatalf("web: %s", v.Status)
	}
	h.s.Apply(cfgWith(false))
	if v, ok := listed(h.s, "web"); ok {
		t.Fatalf("removed server still listed: status %s removed %v note %q", v.Status, v.Removed, v.Note)
	}
	h.gate.open(false)
	h.quiet(100 * time.Millisecond)
	h.w.mu.Lock()
	n := h.w.launches[webDir]
	h.w.mu.Unlock()
	if n != 0 {
		t.Fatalf("the removed server launched %d processes", n)
	}
}

// A second Start during a start's preflight joins it: the first Start's
// caller then waits for the run it started, not the crash before it.
func TestSecondStartJoinsPreflight(t *testing.T) {
	h := fakeHarness(t, config.RestartNo, true)
	if err := h.s.Start(h.name, StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "running", func() bool { return h.live() != nil })
	h.exitLive(t, 1)
	waitFor(t, "crashed", func() bool { st, _, _ := h.state(); return st == Crashed })

	gate := make(chan struct{})
	arrived := make(chan struct{}, 2)
	h.s.SetPortRelease(func(int) {
		arrived <- struct{}{}
		<-gate
	})
	first := make(chan error, 1)
	go func() { first <- h.s.Start(h.name, StartOptions{}) }()
	<-arrived
	h.call(func() { _ = h.s.Start(h.name, StartOptions{}) })
	select {
	case <-arrived:
		t.Fatal("the second Start began a preflight of its own")
	case <-time.After(200 * time.Millisecond):
	}
	close(gate)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	err := h.s.WaitReady(ctx, h.name, time.Now(), time.Second)
	if f, ok := errors.AsType[*waitFailure](err); ok {
		t.Fatalf("the first Start returned, then WaitReady failed with the earlier run: %s", f.reason)
	}
}

// While an automatic restart is in its preflight the server is starting,
// not a crash that nothing restarts: clients notify a crash and hide Stop
// for that.
func TestAutomaticRestartPreflightIsStarting(t *testing.T) {
	h := fakeHarness(t, config.RestartOnFailure, true)
	if err := h.s.Start(h.name, StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "running", func() bool { return h.live() != nil })
	h.exitLive(t, 1)
	waitFor(t, "restart pending", func() bool { _, _, rp := h.state(); return rp })
	h.gate.close(h.daemon)
	go h.tick()
	h.gate.await(t)
	v := viewOf(h.s, h.name)
	if v.Status != Starting || !v.CanStop() {
		t.Fatalf("automatic restart in preflight shown as status %s, restartPending %v, canStop %v", v.Status, v.RestartPending, v.CanStop())
	}
	h.gate.open(false)
}

// A due automatic restart is announced as it begins, and its port counts
// as wanted through the preflight.
func TestDueRestartIsAnnounced(t *testing.T) {
	h := fakeHarness(t, config.RestartOnFailure, true)
	if err := h.s.Start(h.name, StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "running", func() bool { return h.live() != nil })
	h.exitLive(t, 1)
	waitFor(t, "restart pending", func() bool { _, _, rp := h.state(); return rp })
	h.quiet(50 * time.Millisecond)
	ch := h.s.Subscribe()
	defer h.s.Unsubscribe(ch)
	h.gate.close(h.daemon)
	go h.tick()
	h.gate.await(t)
	select {
	case <-ch:
	default:
		t.Fatal("no change announced for the restart in its preflight")
	}
	if !h.s.WantsPort(h.port) {
		t.Fatal("the port of the restart in its preflight does not count as wanted")
	}
	h.gate.open(false)
}

// While a Restart waits for a slow process to exit, a Stop still has
// something to do (it cancels the restart's start) and another Restart
// does not; once a Stop came, neither has.
func TestRestartStopOffersStop(t *testing.T) {
	h := fakeHarness(t, config.RestartNo, false)
	if err := h.s.Start(h.name, StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "running", func() bool { return h.live() != nil })
	p := h.live()
	h.w.mu.Lock()
	p.slow = true
	h.w.mu.Unlock()
	view := func() View {
		for _, v := range h.s.Snapshot(7878) {
			if v.Name == h.name {
				return v
			}
		}
		t.Fatal("no view")
		return View{}
	}
	h.call(func() { _ = h.s.Restart(h.name, StartOptions{}) })
	waitFor(t, "stopping", func() bool { st, _, _ := h.state(); return st == Stopping })
	if v := view(); !v.CanStop() || v.CanRestart() {
		t.Errorf("during a restart's stop: CanStop %v, CanRestart %v; want true, false", v.CanStop(), v.CanRestart())
	}
	h.call(func() { _ = h.s.Stop(h.name) })
	waitFor(t, "the stop", func() bool { return !view().CanStop() })
	if v := view(); v.Status != Stopping || v.CanRestart() {
		t.Errorf("after the Stop: status %s, CanRestart %v; want stopping, false", v.Status, v.CanRestart())
	}
	h.w.mu.Lock()
	h.w.exitLocked(p, 130, true)
	h.w.mu.Unlock()
	h.calls.Wait()
}

// restartPair is a harness with two servers, web in h.dir and api in the
// returned directory, both running; api's leader is slow to stop.
func restartPair(t *testing.T) (h *harness, apiDir string) {
	h = newHarness(t)
	h.name = modelServer
	apiDir = filepath.Join(h.dir, "api")
	if err := os.Mkdir(apiDir, 0o700); err != nil {
		t.Fatal(err)
	}
	server := func(name, dir string) config.Server {
		return config.Server{Name: name, Cmd: "fake", Dir: dir, Enabled: true, Restart: config.RestartNo, Stop: time.Hour, ReadyAfter: time.Nanosecond}
	}
	h.s = h.newSupervisor(&config.Config{Shell: "sh", Servers: []config.Server{server(h.name, h.dir), server("api", apiDir)}})
	t.Cleanup(h.cleanup)
	for _, name := range []string{h.name, "api"} {
		if err := h.s.Start(name, StartOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "both running", func() bool { return h.live() != nil && h.liveIn(apiDir) != nil })
	h.w.mu.Lock()
	h.w.liveLocked(apiDir).slow = true
	h.w.mu.Unlock()
	return h, apiDir
}

func (h *harness) liveIn(dir string) *fakeProc {
	h.w.mu.Lock()
	defer h.w.mu.Unlock()
	return h.w.liveLocked(dir)
}

func (h *harness) launchesIn(dir string) int {
	h.w.mu.Lock()
	defer h.w.mu.Unlock()
	return h.w.launches[dir]
}

// releaseIn lets the slow leader in dir exit.
func (h *harness) releaseIn(dir string) {
	h.w.mu.Lock()
	defer h.w.mu.Unlock()
	if p := h.w.liveLocked(dir); p != nil {
		h.w.exitLocked(p, 130, true)
	}
}

// A server of a bulk restart that stopped before a slower one is still
// restarting while it waits for the others: it stays wanted and offers
// Stop, and then starts with them.
func TestBulkRestartKeepsStopWhileOthersStop(t *testing.T) {
	h, apiDir := restartPair(t)
	h.call(func() { _ = h.s.RestartTogether([]string{h.name, "api"}, StartOptions{Since: time.Now()}) })
	waitFor(t, "web's stop", func() bool { return h.live() == nil && viewOf(h.s, h.name).PID == 0 })
	h.quiet(30 * time.Millisecond)
	if v := viewOf(h.s, h.name); !v.CanStop() || !v.Wanted || v.CanStart() {
		t.Errorf("web stopped while api stops: status %s, CanStop %v, wanted %v, CanStart %v; want a restart under way", v.Status, v.CanStop(), v.Wanted, v.CanStart())
	}
	if n := h.launchesIn(h.dir); n != 1 {
		t.Errorf("web started again (%d launches) before api stopped", n)
	}
	h.releaseIn(apiDir)
	h.calls.Wait()
	waitFor(t, "both started again", func() bool { return h.launchesIn(h.dir) == 2 && h.launchesIn(apiDir) == 2 })
}

// A Stop of a server whose bulk restart waits for a slower server cancels
// its start: it stays stopped while the others start again.
func TestStopCancelsAWaitingBulkRestart(t *testing.T) {
	h, apiDir := restartPair(t)
	h.call(func() { _ = h.s.RestartTogether([]string{h.name, "api"}, StartOptions{Since: time.Now()}) })
	waitFor(t, "web's stop", func() bool { return h.live() == nil && viewOf(h.s, h.name).PID == 0 })
	h.quiet(30 * time.Millisecond)
	if !viewOf(h.s, h.name).CanStop() {
		t.Fatal("web waiting for its restart's start offers no Stop")
	}
	if err := h.s.Stop(h.name); err != nil {
		t.Fatal(err)
	}
	if v := viewOf(h.s, h.name); v.Status != Stopped || v.Wanted || v.CanStop() {
		t.Errorf("after the Stop: status %s, wanted %v, CanStop %v; want stopped", v.Status, v.Wanted, v.CanStop())
	}
	h.releaseIn(apiDir)
	h.calls.Wait()
	waitFor(t, "api started again", func() bool { return h.launchesIn(apiDir) == 2 })
	h.quiet(50 * time.Millisecond)
	if v, n := viewOf(h.s, h.name), h.launchesIn(h.dir); n != 1 || v.Status != Stopped || v.Wanted {
		t.Errorf("web after the restart: status %s, wanted %v, %d launches; want stopped, 1 launch", v.Status, v.Wanted, n)
	}
}

// fire runs the timers due within d of the fake clock, letting each settle.
func (h *harness) fire(d time.Duration) {
	until := h.w.clock().Add(d)
	for tm := h.w.nextTimer(until); tm != nil; tm = h.w.nextTimer(until) {
		go tm.f()
		h.quiet(30 * time.Millisecond)
	}
}

// A process group that a leader which exited on its own left behind, and
// that is still present after SIGKILL, stays the server's until it is
// gone: the server offers Stop and not Start, a Start is refused naming
// the group, an upgrade in place is refused, and a Stop ends the group
// again. Once the group is gone, the server starts.
func TestGroupLeftAfterSIGKILLStaysKnownUntilGone(t *testing.T) {
	h := fakeHarness(t, config.RestartNo, false)
	if err := h.s.Start(h.name, StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "running", func() bool { return h.live() != nil })
	old := h.live()
	h.w.mu.Lock()
	old.orphan, old.stuck = true, true // a member that ignores every signal
	h.w.exitLocked(old, 1, true)
	_ = old.tty.Close()
	old.tty = nil
	h.w.mu.Unlock()
	want := groupSurvivedError{pgid: old.pid}
	waitFor(t, "the group reported", func() bool {
		h.fire(5 * time.Second) // SIGTERM, then SIGKILL 2 s later
		return viewOf(h.s, h.name).Note == want.Error()
	})
	if v := viewOf(h.s, h.name); !v.CanStop() || v.CanStart() || !v.CanRestart() {
		t.Fatalf("with the group left: %s, canStop %v, canStart %v, canRestart %v", v.Status, v.CanStop(), v.CanStart(), v.CanRestart())
	}
	if err := h.s.Start(h.name, StartOptions{}); !errors.As(err, new(groupSurvivedError)) {
		t.Fatalf("Start next to the group returned %v, want %q", err, want)
	}
	if _, err := h.s.PrepareHandoff(); err == nil {
		h.s.CancelHandoff()
		t.Fatal("an upgrade in place was allowed while the group is present")
	}
	stopped := make(chan error, 1)
	go func() { stopped <- h.s.Stop(h.name) }()
	var err error
wait:
	for range 50 {
		h.fire(time.Hour) // the grace period, SIGTERM's 3 s, then killWait
		select {
		case err = <-stopped:
			break wait
		case <-time.After(20 * time.Millisecond):
		}
	}
	if !errors.As(err, new(groupSurvivedError)) {
		t.Fatalf("a Stop of the server with its group left returned %v, want %q", err, want)
	}
	h.w.mu.Lock()
	old.stuck, old.orphan = false, false
	h.w.closeIfGoneLocked(old)
	h.w.mu.Unlock()
	waitFor(t, "the group forgotten", func() bool { v := viewOf(h.s, h.name); return v.CanStart() && v.Note == "" })
	if err := h.s.Start(h.name, StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "relaunch", func() bool { return h.launches() == 2 })
}

// The reader of a server's terminal ends once wait closes the terminal at
// the run's end, also while a process left behind keeps the terminal's
// other side open and outlives its end (here one that ignores SIGKILL).
func TestTerminalReaderEndsWhenTheRunClosesIt(t *testing.T) {
	h := fakeHarness(t, config.RestartNo, false)
	if err := h.s.Start(h.name, StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "running", func() bool { return h.live() != nil })
	h.s.mu.Lock()
	r := h.s.procs[h.name].live()
	h.s.mu.Unlock()
	old := h.live()
	h.w.mu.Lock()
	old.orphan, old.stuck = true, true // keeps the terminal open
	h.w.exitLocked(old, 1, true)
	h.w.mu.Unlock()
	waitFor(t, "the run's end", func() bool {
		h.fire(5 * time.Second) // the wait for the last output, the leftovers' end
		return viewOf(h.s, h.name).Status == Crashed
	})
	select {
	case <-r.copied:
	case <-time.After(2 * time.Second):
		t.Fatal("the terminal's reader still reads after the run closed the terminal")
	}
	h.w.mu.Lock()
	open := old.tty != nil
	h.w.mu.Unlock()
	if !open {
		t.Fatal("the terminal's other side closed, so the test proves nothing")
	}
}
