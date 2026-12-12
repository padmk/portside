package supervisor

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/padmk/portside/internal/config"
)

// Adopt checks every handed-off run before it installs any, and installs
// them all in one step; the runs' observers start only in Recover: a run
// that fails its check is left for Recover to end, and an exit that came
// during the upgrade is observed only once every other run is installed.
func TestAdoptInstallsEveryRunBeforeObservingAny(t *testing.T) {
	w := newFakeWorld()
	root := t.TempDir()
	names := []string{"a", "b", "c"}
	dirs := map[string]string{}
	var servers []config.Server
	for _, name := range names {
		dirs[name] = filepath.Join(root, name)
		if err := os.Mkdir(dirs[name], 0o700); err != nil {
			t.Fatal(err)
		}
		servers = append(servers, config.Server{Name: name, Cmd: "fake", Dir: dirs[name], Enabled: true, Restart: config.RestartNo, Stop: time.Hour})
	}
	cfg := &config.Config{Shell: "sh", Servers: servers}
	stateDir := filepath.Join(root, "state")
	before := newModelSupervisor(w, 0, cfg, stateDir, nil)
	var after *Supervisor
	t.Cleanup(func() {
		w.mu.Lock()
		w.over = true
		for _, p := range w.procs {
			p.orphan = false
			w.exitLocked(p, 137, true)
			w.reapableLocked(p)
			w.closeIfGoneLocked(p)
		}
		w.onExitWait, w.onSameStart = nil, nil
		w.mu.Unlock()
		retireDaemon(before)
		if after != nil {
			retireDaemon(after)
		}
	})
	pids := map[string]int{}
	for _, name := range names {
		if err := before.Start(name, StartOptions{}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, name+"'s process", func() bool {
			w.mu.Lock()
			defer w.mu.Unlock()
			if p := w.liveLocked(dirs[name]); p != nil {
				pids[name] = p.pid
			}
			return pids[name] != 0
		})
	}
	waitFor(t, "every start's end", func() bool {
		before.mu.Lock()
		defer before.mu.Unlock()
		for _, name := range names {
			if before.procs[name].preflights.Load() > 0 {
				return false
			}
		}
		return true
	})
	hs, ok := handOver(before)
	if !ok {
		t.Fatal("PrepareHandoff refused")
	}
	daemon := w.handoff()
	after = newModelSupervisor(w, daemon, cfg, stateDir, nil)

	// a exits during the upgrade, before the new daemon takes it over.
	w.mu.Lock()
	w.exitLocked(w.procs[pids["a"]], 1, true)
	w.mu.Unlock()
	// c's terminal does not come over.
	for i := range hs {
		if hs[i].Name == "c" {
			_ = syscall.Close(hs[i].PTY)
			hs[i].PTY = 1 << 20
		}
	}
	// b's check waits (a second at most) for a's exit to be observed, so
	// an observer that ran before every run was installed would find b
	// missing.
	observed := make(chan struct{})
	var once sync.Once
	var mu sync.Mutex
	var missing []string
	w.mu.Lock()
	w.onExitWait = func(pid int) {
		if pid != pids["a"] {
			return
		}
		after.mu.Lock()
		for _, name := range []string{"a", "b"} {
			if after.procs[name].live() == nil {
				mu.Lock()
				missing = append(missing, name)
				mu.Unlock()
			}
		}
		after.mu.Unlock()
		once.Do(func() { close(observed) })
	}
	w.onSameStart = func(pid int) {
		if pid == pids["b"] {
			select {
			case <-observed:
			case <-time.After(time.Second):
			}
		}
	}
	w.mu.Unlock()

	got := after.Adopt(hs)
	slices.Sort(got)
	if !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("adopted %v, want a and b", got)
	}
	after.mu.Lock()
	cLive, bPID := after.procs["c"].live(), after.procs["b"].livePID()
	after.mu.Unlock()
	if cLive != nil || bPID != pids["b"] {
		t.Fatalf("after Adopt: c live %v, b pid %d (want %d)", cLive != nil, bPID, pids["b"])
	}
	// Recover ends the group of the run that did not come over, and then
	// starts the observers.
	after.Recover(true)
	waitFor(t, "a's exit in the new daemon", func() bool {
		after.mu.Lock()
		defer after.mu.Unlock()
		return after.procs["a"].status() == Crashed
	})
	mu.Lock()
	if len(missing) > 0 {
		t.Errorf("a's exit was observed while %v was not installed yet", missing)
	}
	mu.Unlock()
	w.mu.Lock()
	cEnded := !w.procs[pids["c"]].leader
	w.mu.Unlock()
	if !cEnded {
		t.Error("the process group of the run that failed its check is still running")
	}
}

// A server adopted on the last restart its round allows does not restart
// again when it crashes, and one with a restart left uses it: the budget
// the previous daemon used comes over with the run.
func TestAdoptedServerKeepsItsRestartBudget(t *testing.T) {
	for _, c := range []struct {
		retries int
		restart bool
	}{{maxRetries, false}, {maxRetries - 1, true}} {
		s := lifecycleSupervisor(t, "unused", config.RestartOnFailure)
		cfg := s.procs["web"].cfg
		adopt(t, s, "sleep 0.5; exit 3", Handoff{Config: cfg, Status: Running, Retries: c.retries, StartedAt: time.Now()})
		waitFor(t, "the adopted server's crash", func() bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			p := s.procs["web"]
			return p.live() == nil || p.status() == Crashed
		})
		s.mu.Lock()
		p := s.procs["web"]
		pending, retries, note := p.pending() != nil, p.retries, p.note
		s.mu.Unlock()
		if pending != c.restart {
			t.Errorf("adopted with %d restarts used: restart pending %v (retries %d, note %q), want %v", c.retries, pending, retries, note, c.restart)
		}
		if c.restart && !strings.Contains(note, "restart 5 of 5") {
			t.Errorf("adopted with %d restarts used: note %q, want the last restart", c.retries, note)
		}
	}
}

// An upgrade in place waits while a server's ready_log line is awaited,
// naming the server and the pattern, and goes ahead once that wait is over.
func TestHandoffWaitsForAReadyLogLineOnlyUntilItsDeadline(t *testing.T) {
	old := readyLogTimeout
	readyLogTimeout = 2 * time.Second
	t.Cleanup(func() { readyLogTimeout = old })
	s := lifecycleSupervisor(t, "sleep 60", config.RestartNo)
	s.procs["web"].cfg.ReadyLog = `^Worker ready$`
	if err := s.Start("web", StartOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PrepareHandoff(); err == nil || !strings.Contains(err.Error(), "web is waiting for a line matching ^Worker ready$") {
		t.Fatalf("PrepareHandoff during the wait: %v", err)
	}
	time.Sleep(readyLogTimeout)
	hs, err := s.PrepareHandoff()
	if err != nil {
		t.Fatalf("PrepareHandoff after the wait: %v", err)
	}
	defer s.CancelHandoff()
	if len(hs) != 1 || hs[0].LogReady == nil || *hs[0].LogReady {
		t.Fatalf("handoff %+v, want web not ready by its log", hs)
	}
}

// An automatic restart waiting for a prerequisite the user stopped goes on
// after an upgrade in place as the automatic restart it was: with the
// restarts its round used, and without starting the prerequisite.
func TestUpgradeKeepsAnAutomaticRestartWaitingForItsPrerequisite(t *testing.T) {
	var daemons []*Supervisor
	w, cfg, stateDir := fakeServers(t, &daemons,
		config.Server{Name: "db"},
		config.Server{Name: "app", DependsOn: []string{"db"}, Restart: config.RestartOnFailure},
	)
	before := newModelSupervisor(w, 0, cfg, stateDir, nil)
	daemons = append(daemons, before)
	if err := before.Start("app", StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "db and app running", func() bool {
		return viewOf(before, "db").Status == Running && viewOf(before, "app").Status == Running
	})
	if err := before.Stop("db"); err != nil {
		t.Fatal(err)
	}
	before.mu.Lock()
	before.procs["app"].retries = 2 // two restarts of its round used
	pid := before.procs["app"].livePID()
	before.mu.Unlock()
	w.mu.Lock()
	w.exitLocked(w.procs[pid], 1, true)
	w.mu.Unlock()
	waitFor(t, "app's restart pending", func() bool { return viewOf(before, "app").RestartPending })
	fireDue(w, before, time.Minute)
	waitFor(t, "app waiting for db", func() bool {
		v := viewOf(before, "app")
		return v.Status == Starting && strings.Contains(v.Note, "waiting for db")
	})
	hs, ok := handOver(before)
	if !ok {
		t.Fatal("PrepareHandoff refused")
	}
	daemon := w.handoff()
	after := newModelSupervisor(w, daemon, cfg, stateDir, nil)
	daemons = append(daemons, after)
	after.Adopt(hs)
	after.Recover(true)
	fireDue(w, after, time.Minute)
	waitFor(t, "app waiting for db again", func() bool {
		v := viewOf(after, "app")
		return v.Status == Starting && strings.Contains(v.Note, "waiting for db")
	})
	time.Sleep(100 * time.Millisecond)
	if v, n := viewOf(after, "db"), launchesIn(w, after, "db"); v.Status != Stopped || n != 1 {
		t.Fatalf("db after the upgrade: %s, %d launches; the user stopped it", v.Status, n)
	}
	if v := viewOf(after, "app"); v.Restarts != 3 {
		t.Fatalf("app after the upgrade: %d restarts of its round, want 3", v.Restarts)
	}
}

// A handed-over run that ended with a start asked for after it starts
// that start only once Recover has run, and not at all when a stop came
// during the upgrade (Recover without restore, then the shutdown).
func TestAdoptedRunStartsItsNextOnlyAfterRecover(t *testing.T) {
	for _, restore := range []bool{true, false} {
		t.Run(fmt.Sprintf("restore=%v", restore), func(t *testing.T) {
			var daemons []*Supervisor
			w, cfg, stateDir := fakeServers(t, &daemons, config.Server{Name: "app"})
			before := newModelSupervisor(w, 0, cfg, stateDir, nil)
			daemons = append(daemons, before)
			if err := before.Start("app", StartOptions{}); err != nil {
				t.Fatal(err)
			}
			waitFor(t, "app running", func() bool { return viewOf(before, "app").Status == Running })
			before.mu.Lock()
			pid := before.procs["app"].livePID()
			before.mu.Unlock()
			w.mu.Lock()
			w.exitLocked(w.procs[pid], 0, false) // ended, not yet reaped
			w.mu.Unlock()
			if err := before.Start("app", StartOptions{Since: time.Now()}); err != nil {
				t.Fatal(err)
			}
			hs, ok := handOver(before)
			if !ok || len(hs) != 1 || hs[0].Next == nil {
				t.Fatalf("handoff %+v (%v), want app with its next start", hs, ok)
			}
			daemon := w.handoff()
			w.mu.Lock()
			w.reapableLocked(w.procs[pid])
			w.mu.Unlock()
			after := newModelSupervisor(w, daemon, cfg, stateDir, nil)
			daemons = append(daemons, after)
			after.Adopt(hs)
			time.Sleep(200 * time.Millisecond)
			if n := launchesIn(w, after, "app"); n != 1 {
				t.Fatalf("app launched %d times before Recover, want 1", n)
			}
			after.Recover(restore)
			if !restore {
				after.Shutdown(nil)
				time.Sleep(200 * time.Millisecond)
				if n := launchesIn(w, after, "app"); n != 1 {
					t.Fatalf("app launched %d times after a stop during the upgrade, want 1", n)
				}
				return
			}
			waitFor(t, "app's next start", func() bool { return launchesIn(w, after, "app") == 2 })
		})
	}
}

// An upgrade in place waits while the processes a leader that exited on
// its own left behind are being ended, also while its last output still
// drains: the exec would cut that end short before SIGKILL.
func TestUpgradeWaitsForTheEndOfWhatALeaderLeft(t *testing.T) {
	var daemons []*Supervisor
	w, cfg, stateDir := fakeServers(t, &daemons, config.Server{Name: "app"})
	s := newModelSupervisor(w, 0, cfg, stateDir, nil)
	daemons = append(daemons, s)
	if err := s.Start("app", StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "app running", func() bool { return viewOf(s, "app").Status == Running })
	s.mu.Lock()
	pid := s.procs["app"].livePID()
	s.mu.Unlock()
	// The member left behind ignores SIGTERM and keeps the terminal open,
	// so the run still drains.
	w.mu.Lock()
	w.procs[pid].orphan = true
	w.exitLocked(w.procs[pid], 1, true)
	w.mu.Unlock()
	waitFor(t, "the end of what app left", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.endings) == 1 && s.procs["app"].live() != nil
	})
	if _, err := s.PrepareHandoff(); err == nil || !strings.Contains(err.Error(), "the processes app left behind are being ended") {
		if err == nil {
			s.CancelHandoff()
		}
		t.Fatalf("PrepareHandoff while app's leftovers are ended: %v", err)
	}
}

// A server whose restarts had given up and that waited for a retry after
// retry_after under v0.12.2 stays down after an upgrade to this daemon,
// which has no such retries, and its note no longer announces one.
func TestUpgradeFromV0122DoesNotStartAServerWaitingForARetry(t *testing.T) {
	var daemons []*Supervisor
	w, cfg, stateDir := fakeServers(t, &daemons, config.Server{Name: "api", Restart: config.RestartOnFailure})
	now := w.clock()
	saved := map[string]any{
		"running": []string{"api"},
		"servers": map[string]any{"api": map[string]any{
			"status": "crashed", "note": "exited with code 1; gave up after 5 restarts, restarting in 4m0s",
			"exitCode": 1, "hasExit": true, "exitedAt": now.Add(-time.Minute),
			"retryAt": now.Add(4 * time.Minute), "trigger": "start",
		}},
		"saved": now,
	}
	data, err := json.Marshal(saved)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "state.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	s := newModelSupervisor(w, 0, cfg, stateDir, nil)
	daemons = append(daemons, s)
	s.Adopt(nil)
	s.Recover(true)
	fireDue(w, s, 10*time.Minute)
	time.Sleep(100 * time.Millisecond)
	v := viewOf(s, "api")
	if n := launchesIn(w, s, "api"); n != 0 || v.Status != Crashed || v.Wanted {
		t.Fatalf("api after the upgrade: %s, wanted %v, %d launches; want crashed and down", v.Status, v.Wanted, n)
	}
	if want := "exited with code 1; gave up after 5 restarts"; v.Note != want {
		t.Fatalf("api's note %q, want %q", v.Note, want)
	}
}

// After an upgrade during which a stop came (Recover(false)), an adopted
// server the new config dropped is stopped only by the shutdown that
// follows, once the observers that see its exit run: a Stop before them
// could not see it exit on Ctrl-C and would take it for a group that
// survived SIGKILL.
func TestStopDuringUpgradeEndsADroppedServerOnceItsExitIsSeen(t *testing.T) {
	var daemons []*Supervisor
	w, cfg, stateDir := fakeServers(t, &daemons,
		config.Server{Name: "old", Stop: 200 * time.Millisecond},
		config.Server{Name: "app"},
	)
	before := newModelSupervisor(w, 0, cfg, stateDir, nil)
	daemons = append(daemons, before)
	if err := before.Start("old", StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "old running", func() bool { return viewOf(before, "old").Status == Running })
	before.mu.Lock()
	pid := before.procs["old"].livePID()
	before.mu.Unlock()
	hs, ok := handOver(before)
	if !ok {
		t.Fatal("PrepareHandoff refused")
	}
	after := newModelSupervisor(w, w.handoff(), &config.Config{Shell: "sh", Restore: true, Servers: cfg.Servers[1:]}, stateDir, nil)
	daemons = append(daemons, after)
	after.Adopt(hs)
	after.Recover(false)
	// The daemon's shutdown comes a moment later; nothing ends old before it.
	fireDue(w, after, 10*time.Second)
	time.Sleep(50 * time.Millisecond)
	w.mu.Lock()
	leader := w.procs[pid].leader
	w.mu.Unlock()
	if !leader {
		t.Fatal("old was stopped before the shutdown observed its exit")
	}
	after.Shutdown(nil)
	after.mu.Lock()
	survivor := after.survivorLocked("old") != nil
	after.mu.Unlock()
	w.mu.Lock()
	reaped := w.procs[pid].reaped
	w.mu.Unlock()
	if survivor || !reaped {
		t.Fatalf("old after the shutdown: survived SIGKILL %v, reaped %v; want it reaped on its Ctrl-C", survivor, reaped)
	}
}
