package supervisor

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/padmk/portside/internal/api"
	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/ports"
	"github.com/padmk/portside/internal/procgroup"
	"github.com/padmk/portside/internal/supervisor/host"
	"github.com/padmk/portside/internal/supervisor/loop"
)

// A starting run's check that finds nothing on its port, once the run has
// started readinessNoteDelay ago, names the ports its process tree
// listens on instead. A running server that stops answering shows it
// only after listenerLossDelay (a hot reload's gap passes unseen), and the
// address clients get is the loopback host that answered.
func TestReadinessDiagnosticsAndReloadGrace(t *testing.T) {
	t.Parallel()
	s := lifecycleSupervisor(t, "sleep 60", config.RestartNo)
	const run = loop.RunID("r1")
	s.mu.Lock()
	// A snapshot of its own that the host's later ones do not replace.
	s.snap = host.NewSnapshot(loop.AppliedConfig{Gen: 1, Global: s.appliedLocked()},
		[]loop.View{{Name: "web", Wanted: true, Status: loop.Running, Run: run}},
		map[loop.RunID]host.RunInfo{run: {Server: "web", Phase: loop.Live, Held: true, Running: true, PGID: 1 << 24, Port: 4802}}, false)
	s.mu.Unlock()
	def := watchDef{server: "web", port: 4802}
	ev, _ := s.recordReadiness(run, def, probeResult{reason: "waiting for port 4802", inspected: true, listen: []int{4803}}, time.Now().Add(-11*time.Second), time.Now())
	if ev.Ready || !strings.Contains(ev.Reason, "listening on 4803, not 4802") {
		t.Fatalf("wrong-port check: %+v", ev)
	}
	if ev, _ = s.recordReadiness(run, def, probeResult{reason: "waiting for port 4802"}, time.Now(), time.Now()); ev.Ready || ev.Reason != "" {
		t.Fatalf("a check right after the start says why: %+v", ev)
	}
	if _, wasReady := s.recordReadiness(run, def, probeResult{ready: true, host: "::1"}, time.Now(), time.Now()); wasReady {
		t.Fatal("ready before the loop latched it")
	}
	s.mu.Lock()
	info := s.snap.Runs[run]
	info.Ready = true
	s.snap.Runs[run] = info
	s.mu.Unlock()
	ev, wasReady := s.recordReadiness(run, def, probeResult{reason: "waiting for port 4802"}, time.Now(), time.Now())
	if !wasReady || ev.Reason != "not listening on :4802" {
		t.Fatalf("a lost listener: %+v, was ready %v", ev, wasReady)
	}
	s.mu.Lock()
	info.Lost = ev.Reason
	s.snap.Runs[run] = info
	s.mu.Unlock()
	if v := viewOf(s, "web"); v.Unready || v.Note != "" {
		t.Fatalf("a hot reload gap shows at once: %+v", v)
	}
	s.mu.Lock()
	s.recs["web"].missingSince = time.Now().Add(-listenerLossDelay)
	s.mu.Unlock()
	v := viewOf(s, "web")
	if !v.Unready || v.Note != "not listening on :4802" {
		t.Fatalf("a lost listener after the grace: unready %v, note %q", v.Unready, v.Note)
	}
	if v.URL != "http://[::1]:4802" {
		t.Fatal(v.URL)
	}
}

// A start until ready of a running server is answered by that run's
// checks: a listener that went away keeps it unready, and the answer
// carries the run's last output; a probe reports a health path's answer.
func TestStartUntilReadyRechecksListenerAndHealth(t *testing.T) {
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }))
	port := h.Listener.Addr().(*net.TCPAddr).Port
	if _, reason := probeReady(t.Context(), port, "/health"); !strings.Contains(reason, "health /health answers 500") {
		t.Fatalf("health probe: %q", reason)
	}
	h.Close()

	s := lifecycleSupervisor(t, listenCmd(t), config.RestartNo)
	editWeb(s, func(sv *config.Server) { sv.Port = freePort(t) })
	if err := s.Start("web", untilReady(10*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(viewOf(s, "web").PID, syscall.SIGUSR1); err != nil {
		t.Fatal(err)
	}
	waitLog(t, s, "web", "closed")
	// The run's checks find the loss; a start until ready then waits for
	// the listener and answers with the run's last lines.
	waitFor(t, "the loss checked", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		v, _ := s.snapViewLocked("web")
		return s.snap.Runs[v.Run].Lost != ""
	})
	if err := s.Start("web", untilReady(3*time.Second)); err == nil || !strings.Contains(err.Error(), "not ready after 3s") || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("missing listener: %v", err)
	}
}

func TestIPv6Readiness(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skip(err)
	}
	h := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "ok") }))
	h.Listener.Close()
	h.Listener = ln
	h.Start()
	defer h.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	if host, reason := probeReady(t.Context(), port, "/health"); host != "::1" {
		t.Fatalf("host %q, reason %q", host, reason)
	}
}

func TestStopCancelsAutomaticRestart(t *testing.T) {
	t.Parallel()
	s := lifecycleSupervisor(t, "printf 'first error\nsecond error\nthird error\n'; exit 7", config.RestartOnFailure)
	// A start until ready fails with the run's exit and its last lines,
	// whether or not the run was seen running before it ended.
	err := s.Start("web", untilReady(5*time.Second))
	if err == nil || !strings.Contains(err.Error(), "exited with code 7") || !strings.Contains(err.Error(), "third error") {
		t.Fatalf("crash detail: %v", err)
	}
	if !s.Snapshot(19000)[0].RestartPending {
		t.Fatal("restart not reported pending")
	}
	if err := s.Stop("web"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1200 * time.Millisecond)
	v := s.Snapshot(19000)[0]
	if v.RestartPending || v.PID != 0 || v.Wanted || v.Restarts != 0 {
		t.Fatalf("stop failed: %+v", v)
	}
}

func TestWantsPortWhileStartingOrRunning(t *testing.T) {
	t.Parallel()
	s := lifecycleSupervisor(t, "sleep 60", config.RestartNo)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()
	editWeb(s, func(sv *config.Server) { sv.Port = port })
	if s.WantsPort(port) {
		t.Fatal("stopped server wants its port")
	}
	if err := s.Start("web", StartOptions{}); err != nil {
		t.Fatal(err)
	}
	if !s.WantsPort(port) {
		t.Fatal("starting server does not want its port")
	}
	if err := s.Stop("web"); err != nil {
		t.Fatal(err)
	}
	if s.WantsPort(port) {
		t.Fatal("stopped server still wants its port")
	}
}

func TestRecoverCrashStateAndLogs(t *testing.T) {
	t.Parallel()
	// The process exits only once the test has seen Start return, so the
	// session is proven and the intent saved before the crash.
	release := filepath.Join(t.TempDir(), "release")
	s := lifecycleSupervisor(t, "while [ ! -e "+release+" ]; do sleep 0.01; done; printf 'persistent failure\n'; exit 9", config.RestartNo)
	if err := s.Start("web", StartOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "web crashed", func() bool { return viewOf(s, "web").Status == api.Crashed })
	s.Shutdown(nil)
	recovered := openAt(s.Config(), filepath.Dir(s.state))
	recovered.env.Store(os.Environ())
	t.Cleanup(func() { recovered.Shutdown(nil) })
	recovered.Recover()
	v := recovered.Snapshot(19000)[0]
	if v.Status != api.Crashed || v.ExitCode == nil || *v.ExitCode != 9 || v.ExitedAt == nil {
		t.Fatalf("lost crash: %+v", v)
	}
	logs, _ := recovered.Logs("web")
	if raw := string(logs.Raw()); !strings.Contains(raw, "persistent failure") || !strings.Contains(raw, "daemon restarted") {
		t.Fatal(raw)
	}
}

// The name is the identity: a config that renames a running server stops
// it under its old name and adds the new name stopped, with a log of its
// own; it starts on request. Apply returns once the config applies; the
// old group ends afterwards.
func TestRenameStopsTheOldAndAddsTheNew(t *testing.T) {
	t.Parallel()
	s := lifecycleSupervisor(t, "sleep 60 & sleep 60", config.RestartNo)
	if err := s.Start("web", StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, s, "web", api.Running)
	pgid := viewOf(s, "web").PID
	logs, _ := s.Logs("web")
	cfg := *s.Config()
	cfg.Servers = append([]config.Server(nil), cfg.Servers...)
	cfg.Servers[0].Name = "renamed"
	s.apply(&cfg)
	waitFor(t, "the old server's group to end", func() bool { live, err := procgroup.Live(pgid); return err == nil && !live })
	if v := viewOf(s, "renamed"); v.Status != api.Stopped || v.Wanted || v.PID != 0 {
		t.Fatalf("renamed = %+v", v)
	}
	if next, _ := s.Logs("renamed"); next == logs {
		t.Fatal("the new name took over the old log")
	}
	waitGone(t, s, "web")
	if err := s.Start("renamed", StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, s, "renamed", api.Running)
}

// waitGone waits until the supervisor no longer knows name.
func waitGone(t *testing.T, s *Supervisor, name string) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if _, ok := s.Logs(name); !ok {
			return
		}
	}
	t.Fatalf("%s is still known", name)
}

// A running server is stale once the login environment it started with
// changed, but not before that environment was read; a reload that
// changes what its launch reads from the config (here the global env)
// restarts it with the new settings instead.
func TestEffectiveLaunchSettingsStale(t *testing.T) {
	t.Parallel()
	s := lifecycleSupervisor(t, "sleep 60", config.RestartNo)
	if err := s.Start("web", StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "web running", func() bool { return viewOf(s, "web").PID != 0 })
	if viewOf(s, "web").Stale {
		t.Fatal("fresh launch stale")
	}
	base, _ := s.env.Cached(false)
	s.env.Store(nil)
	if viewOf(s, "web").Stale {
		t.Fatal("stale against an unknown login environment")
	}
	s.env.Store(append(slices.Clone(base), "SHELL_REFRESH_TEST=value"))
	if !viewOf(s, "web").Stale {
		t.Fatal("login environment refresh ignored")
	}
	first := viewOf(s, "web").PID
	cfg := *s.Config()
	cfg.Env = map[string]string{"GLOBAL_TEST_VALUE": "changed"}
	s.apply(&cfg)
	waitFor(t, "web restarted", func() bool { v := viewOf(s, "web"); return v.PID != 0 && v.PID != first })
	if viewOf(s, "web").Stale {
		t.Fatal("stale after the restart the reload asked for")
	}
}

// A Stop while a start's spec is being built wins: the start launches
// nothing, and the server stays stopped.
func TestStopWinsWhileTheSpecIsBuilt(t *testing.T) {
	s := lifecycleSupervisor(t, "sleep 60", config.RestartNo)
	editWeb(s, func(sv *config.Server) { sv.Port = freePort(t) })
	entered, release := make(chan struct{}), make(chan struct{})
	s.SetPortRelease(func(context.Context, int) { close(entered); <-release })
	started, stopped := make(chan error, 1), make(chan error, 1)
	go func() { started <- s.Start("web", StartOptions{}) }()
	receiveWithin(t, entered)
	go func() { stopped <- s.Stop("web") }()
	waitFor(t, "the stop to be taken", func() bool { return !loopViewOf(s, "web").Wanted })
	close(release)
	if err := receiveWithin(t, stopped); err != nil {
		t.Fatal(err)
	}
	_ = receiveWithin(t, started) // the start is withdrawn by the stop
	if v := viewOf(s, "web"); v.Status != api.Stopped || v.Wanted || v.PID != 0 {
		t.Fatalf("the start undid the stop: %+v", v)
	}
}

func TestUsageCheckRefreshesStaleExternalOwner(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("lsof"); err != nil {
		if _, err := exec.LookPath("ss"); err != nil {
			t.Skip("no listener owner tool")
		}
	}
	s := lifecycleSupervisor(t, "sleep 60", config.RestartNo)
	h := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer h.Close()
	port := h.Listener.Addr().(*net.TCPAddr).Port
	editWeb(s, func(sv *config.Server) { sv.Port = port })
	p := s.recFor("web")
	p.external = &ports.Listener{Port: port, PID: os.Getpid(), Command: "cached", Start: "stale process identity"}
	s.check(context.Background(), map[string]int{"web": port}, true)
	if p.external == nil || p.external.Command == "cached" || p.external.PID != os.Getpid() || p.external.Start == "stale process identity" {
		t.Fatalf("owner not refreshed: %+v", p.external)
	}
}

// waitLog waits until a server's scrollback contains want.
func waitLog(t *testing.T, s *Supervisor, name, want string) {
	t.Helper()
	lb, _ := s.Logs(name)
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(string(lb.Raw()), want) {
		if time.Now().After(deadline) {
			t.Fatalf("%s output lacks %q: %q", name, want, lb.Raw())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// With restore on, Recover brings back the servers the saved state lists
// as running, also one that had crashed.
func TestRecoverRestoresTheSavedServers(t *testing.T) {
	t.Parallel()
	dir, state := t.TempDir(), stateDir(t)
	prev := persisted{
		Format:  stateFormat,
		Running: []loop.RecordID{"r1", "r2"},
		Servers: map[loop.RecordID]exitState{"r1": {Name: "web", Status: api.Crashed, Note: "exit status 3", Exit: loop.ExitFact{Code: 3, Known: true, At: time.Now().UnixNano()}}, "r2": {Name: "api"}},
	}
	data, err := json.Marshal(prev)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "state.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Shell: "sh", Port: 19000, Restore: true, Servers: []config.Server{
		{Name: "web", Cmd: "sleep 60", Dir: dir, Enabled: true, Restart: config.RestartOnFailure, Stop: time.Second},
		{Name: "api", Cmd: "sleep 60", Dir: dir, Enabled: true, Restart: config.RestartNo, Stop: time.Second},
	}}
	s := testSupervisor(t, cfg, state)
	s.Recover()
	// The restored starts launch once their specs are built.
	for _, name := range []string{"web", "api"} {
		waitFor(t, name+" restored", func() bool { return viewOf(s, name).PID != 0 })
		if v := viewOf(s, name); !v.Wanted {
			t.Errorf("%s not restored: %+v", v.Name, v)
		}
	}
}
