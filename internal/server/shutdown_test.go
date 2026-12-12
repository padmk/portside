package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/supervisor"
)

// shuttingDown serves the API for two servers, a and b, whose Ctrl-C takes
// a second to end them, starts both and begins the daemon's shutdown the
// way the daemon does. It returns the state directory and a channel that
// closes once the shutdown has returned.
func shuttingDown(t *testing.T, extra ...config.Server) (sup *supervisor.Supervisor, call func(method, path, body string) (int, []byte), state string, done chan struct{}) {
	t.Helper()
	srv := func(name string) config.Server {
		return config.Server{
			Name: name, Dir: t.TempDir(), Enabled: true, Restart: config.RestartNo, Stop: 5 * time.Second,
			Cmd: `trap 'sleep 1; exit 0' INT; echo up; while :; do sleep 0.1; done`,
		}
	}
	cfg := &config.Config{Shell: "sh", Port: 7999, Servers: append([]config.Server{srv("a"), srv("b")}, extra...)}
	s, sup, call := newAPIServer(t, cfg, func(o *Options) { state = o.StateDir })
	for _, name := range []string{"a", "b"} {
		if err := sup.Start(name, supervisor.StartOptions{}); err != nil {
			t.Fatal(err)
		}
		waitView(t, sup, name, "running", func(v supervisor.View) bool { return v.PID != 0 })
	}
	time.Sleep(300 * time.Millisecond) // the traps are set
	done = make(chan struct{})
	go func() { sup.Shutdown(s.CloseCommands); close(done) }()
	waitView(t, sup, "b", "stopping", func(v supervisor.View) bool { return v.Status == supervisor.Stopping })
	return sup, call, state, done
}

// restoreSet reads the servers the next daemon start restores.
func restoreSet(t *testing.T, state string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(state, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var st struct {
		Running []string `json:"running"`
	}
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatal(err)
	}
	return st.Running
}

// A Stop that arrives over the API while the daemon's shutdown drains the
// servers is acknowledged only once the final state is written, and that
// state no longer restores the server.
func TestStopDuringShutdownIsNotRestored(t *testing.T) {
	_, call, state, done := shuttingDown(t)
	if code, body := call(http.MethodPost, "/api/servers/b/stop", "{}"); code != http.StatusOK {
		t.Fatalf("stop: %d %s", code, body)
	}
	// The answer comes after the final write.
	if got := restoreSet(t, state); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("restored after the shutdown: %v, want [a]", got)
	}
	<-done
	// Once the shutdown has written the state, a Stop is refused.
	if code, body := call(http.MethodPost, "/api/servers/a/stop", "{}"); code == http.StatusOK || !strings.Contains(string(body), "shutting down") {
		t.Fatalf("stop after the shutdown: %d %s", code, body)
	}
}

// A Start or Restart during the shutdown is refused and launches nothing.
func TestStartDuringShutdownIsRefused(t *testing.T) {
	c := config.Server{Name: "c", Dir: t.TempDir(), Enabled: true, Restart: config.RestartNo, Cmd: `echo up; sleep 30`}
	sup, call, state, done := shuttingDown(t, c)
	for _, action := range []string{"start", "restart"} {
		if code, body := call(http.MethodPost, "/api/servers/c/"+action, "{}"); code == http.StatusOK || !strings.Contains(string(body), "shutting down") {
			t.Fatalf("%s: %d %s", action, code, body)
		}
	}
	if code, body := call(http.MethodPost, "/api/bulk", `{"action":"start","names":["c"]}`); code != http.StatusOK || !strings.Contains(string(body), "shutting down") {
		t.Fatalf("bulk start: %d %s", code, body)
	}
	<-done
	if v := viewNamed(t, sup, "c"); v.Status != supervisor.Stopped || v.PID != 0 || v.Wanted {
		t.Fatalf("c after the refused starts: %s, pid %d, wanted %v", v.Status, v.PID, v.Wanted)
	}
	if got := restoreSet(t, state); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("restored after the shutdown: %v, want [a b]", got)
	}
}

// A Stop accepted during the shutdown whose final state cannot be written
// reports that to its caller instead of an acknowledged stop.
func TestStopDuringShutdownReportsAFailedWrite(t *testing.T) {
	_, call, state, done := shuttingDown(t)
	if err := os.Chmod(state, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(state, 0o700) })
	code, body := call(http.MethodPost, "/api/servers/b/stop", "{}")
	<-done
	if code == http.StatusOK || !strings.Contains(string(body), "could not save") {
		t.Fatalf("stop with an unwritable state: %d %s", code, body)
	}
}

// Once the shutdown route has answered, nothing starts: a kill action's
// start of thenStart already in its preflight launches no process, also
// while the daemon has not begun its shutdown yet.
func TestShutdownRouteKeepsAStartInPreflightFromLaunching(t *testing.T) {
	cfg := killConfig(t, freePort(t))
	shutdown := make(chan struct{})
	s, sup, call := newAPIServer(t, cfg, func(o *Options) {
		o.Shutdown = func(bool) { <-shutdown } // the daemon's shutdown has not begun
	})
	defer close(shutdown)
	preflight, release := make(chan struct{}), make(chan struct{})
	sup.SetPortRelease(func(int) { close(preflight); <-release })
	h := &fakeHolder{pid: fakePID, start: "S", gone: true}
	s.killSys = h.system(cfg.Servers[0].Port)
	done := make(chan struct{})
	go func() {
		defer close(done)
		call(http.MethodPost, "/api/listeners/kill", killRequest(cfg.Servers[0].Port, "S", false, "web"))
	}()
	<-preflight
	if code, out := call(http.MethodPost, "/api/shutdown", "{}"); code != http.StatusOK {
		t.Fatalf("shutdown: %d %s", code, out)
	}
	close(release)
	<-done
	time.Sleep(100 * time.Millisecond)
	if v := viewNamed(t, sup, "web"); v.PID != 0 {
		t.Fatalf("web launched as pid %d after the shutdown was accepted", v.PID)
	}
	if code, body := call(http.MethodPost, "/api/servers/web/start", "{}"); code == http.StatusOK || !strings.Contains(string(body), "shutting down") {
		t.Fatalf("start after the shutdown was accepted: %d %s", code, body)
	}
}

// Once the shutdown route has answered, and before the daemon's shutdown
// begins, a Restart (also a bulk one) is refused like a Start: it leaves
// the stopped server stopped and unwanted, so the final state does not
// restore it.
func TestShutdownRouteRefusesRestarts(t *testing.T) {
	cfg := killConfig(t, freePort(t))
	shutdown := make(chan struct{})
	s, sup, call := newAPIServer(t, cfg, func(o *Options) {
		o.Shutdown = func(bool) { <-shutdown } // the daemon's shutdown has not begun
	})
	if code, out := call(http.MethodPost, "/api/shutdown", "{}"); code != http.StatusOK {
		t.Fatalf("shutdown: %d %s", code, out)
	}
	if code, body := call(http.MethodPost, "/api/servers/web/restart", "{}"); code == http.StatusOK || !strings.Contains(string(body), "shutting down") {
		t.Fatalf("restart after the shutdown was accepted: %d %s", code, body)
	}
	if code, body := call(http.MethodPost, "/api/bulk", `{"action":"restart","names":["web"]}`); code != http.StatusOK || !strings.Contains(string(body), "shutting down") {
		t.Fatalf("bulk restart after the shutdown was accepted: %d %s", code, body)
	}
	if v := viewNamed(t, sup, "web"); v.Status != supervisor.Stopped || v.Wanted {
		t.Fatalf("web after the refused restarts: %s, wanted %v", v.Status, v.Wanted)
	}
	close(shutdown)
	sup.Shutdown(s.CloseCommands)
	if got := restoreSet(t, s.opt.StateDir); len(got) != 0 {
		t.Fatalf("restored after the shutdown: %v, want none", got)
	}
}
