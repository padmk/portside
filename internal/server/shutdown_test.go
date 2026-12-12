package server

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/padmk/portside/internal/api"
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
		waitView(t, sup, name, "running", func(v api.View) bool { return v.PID != 0 })
	}
	time.Sleep(300 * time.Millisecond) // the traps are set
	done = make(chan struct{})
	go func() { sup.Shutdown(s.CloseCommands); close(done) }()
	waitView(t, sup, "b", "stopping", func(v api.View) bool { return v.Status == api.Stopping })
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
		Running []string                         `json:"running"`
		Servers map[string]struct{ Name string } `json:"servers"`
	}
	if err := json.Unmarshal(data, &st); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, id := range st.Running {
		names = append(names, st.Servers[id].Name)
	}
	return names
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
	// Once the shutdown has written the state, a Stop is answered busy.
	if code, body := call(http.MethodPost, "/api/servers/a/stop", "{}"); !busyReply(code, body) {
		t.Fatalf("stop after the shutdown: %d %s", code, body)
	}
}

// A Start or Restart during the shutdown is answered busy and launches
// nothing.
func TestStartDuringShutdownIsRefused(t *testing.T) {
	c := config.Server{Name: "c", Dir: t.TempDir(), Enabled: true, Restart: config.RestartNo, Cmd: `echo up; sleep 30`}
	sup, call, state, done := shuttingDown(t, c)
	for _, action := range []string{"start", "restart"} {
		if code, body := call(http.MethodPost, "/api/servers/c/"+action, "{}"); !busyReply(code, body) {
			t.Fatalf("%s: %d %s", action, code, body)
		}
	}
	if code, body := call(http.MethodPost, "/api/bulk", `{"action":"start","names":["c"]}`); code != http.StatusOK || !busyBulk(body) {
		t.Fatalf("bulk start: %d %s", code, body)
	}
	<-done
	if v := viewNamed(t, sup, "c"); v.Status != api.Stopped || v.PID != 0 || v.Wanted {
		t.Fatalf("c after the refused starts: %s, pid %d, wanted %v", v.Status, v.PID, v.Wanted)
	}
	if got := restoreSet(t, state); !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("restored after the shutdown: %v, want [a b]", got)
	}
}

// Once the shutdown route has answered, nothing starts: a start already in
// its preflight launches no process, also while the daemon has not begun
// its shutdown yet.
func TestShutdownRouteKeepsAStartInPreflightFromLaunching(t *testing.T) {
	cfg := killConfig(t, freePort(t))
	shutdown := make(chan struct{})
	_, sup, call := newAPIServer(t, cfg, func(o *Options) {
		o.Shutdown = func() { <-shutdown } // the daemon's shutdown has not begun
	})
	defer close(shutdown)
	preflight, release := make(chan struct{}), make(chan struct{})
	sup.SetPortRelease(func(context.Context, int) { close(preflight); <-release })
	done := make(chan struct{})
	go func() {
		defer close(done)
		call(http.MethodPost, "/api/servers/web/start", "{}")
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
	if code, body := call(http.MethodPost, "/api/servers/web/start", "{}"); !busyReply(code, body) {
		t.Fatalf("start after the shutdown was accepted: %d %s", code, body)
	}
}

// Once the shutdown route has answered, and before the daemon's shutdown
// begins, a Restart (also a bulk one) is answered busy like a Start: it leaves
// the stopped server stopped and unwanted, so the final state does not
// restore it.
func TestShutdownRouteRefusesRestarts(t *testing.T) {
	cfg := killConfig(t, freePort(t))
	shutdown := make(chan struct{})
	s, sup, call := newAPIServer(t, cfg, func(o *Options) {
		o.Shutdown = func() { <-shutdown } // the daemon's shutdown has not begun
	})
	if code, out := call(http.MethodPost, "/api/shutdown", "{}"); code != http.StatusOK {
		t.Fatalf("shutdown: %d %s", code, out)
	}
	if code, body := call(http.MethodPost, "/api/servers/web/restart", "{}"); !busyReply(code, body) {
		t.Fatalf("restart after the shutdown was accepted: %d %s", code, body)
	}
	if code, body := call(http.MethodPost, "/api/bulk", `{"action":"restart","names":["web"]}`); code != http.StatusOK || !busyBulk(body) {
		t.Fatalf("bulk restart after the shutdown was accepted: %d %s", code, body)
	}
	if v := viewNamed(t, sup, "web"); v.Status != api.Stopped || v.Wanted {
		t.Fatalf("web after the refused restarts: %s, wanted %v", v.Status, v.Wanted)
	}
	close(shutdown)
	sup.Shutdown(s.CloseCommands)
	if got := restoreSet(t, s.opt.StateDir); len(got) != 0 {
		t.Fatalf("restored after the shutdown: %v, want none", got)
	}
}

// A deliberate stop (no restart follows, not a stop of everything) is
// recorded before the shutdown route answers, so a crash right after the
// answer cannot bring the daemon back; a restart and a stop of everything
// record nothing here, and a stop that cannot be recorded is refused.
func TestShutdownRouteRecordsTheStopBeforeItAnswers(t *testing.T) {
	for _, c := range []struct {
		name, body string
		markErr    error
		wantMark   bool
		wantCode   int
	}{
		{"a stop", "{}", nil, true, http.StatusOK},
		{"a restart", `{"restart":true}`, nil, false, http.StatusOK},
		{"a stop of everything", `{"all":true}`, nil, false, http.StatusOK},
		{"a stop that cannot be recorded", "{}", os.ErrPermission, true, http.StatusInternalServerError},
	} {
		t.Run(c.name, func(t *testing.T) {
			var marked atomic.Bool
			shut := make(chan struct{}, 1)
			_, _, call := newAPIServer(t, killConfig(t, freePort(t)), func(o *Options) {
				o.MarkStop = func() error { marked.Store(true); return c.markErr }
				o.Shutdown = func() { shut <- struct{}{} }
			})
			code, out := call(http.MethodPost, "/api/shutdown", c.body)
			if code != c.wantCode {
				t.Fatalf("shutdown: %d %s, want %d", code, out, c.wantCode)
			}
			if marked.Load() != c.wantMark {
				t.Fatalf("when the route answered, the stop was recorded: %v, want %v", marked.Load(), c.wantMark)
			}
			if c.wantCode != http.StatusOK {
				select {
				case <-shut:
					t.Fatal("a stop that could not be recorded shut the daemon down")
				case <-time.After(300 * time.Millisecond):
				}
				if code, body := call(http.MethodPost, "/api/servers/web/start", "{}"); code != http.StatusOK {
					t.Fatalf("a start after the refused stop: %d %s", code, body)
				}
			}
		})
	}
}
