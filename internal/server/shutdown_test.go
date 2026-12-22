package server

import (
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
			Name: name, Dir: t.TempDir(), Enabled: true, Restart: config.RestartNo, Stop: 5 * time.Second, ReadyLog: "up",
			Cmd: `trap 'sleep 1; exit 0' INT; echo up; while :; do sleep 0.1; done`,
		}
	}
	cfg := &config.Config{Shell: "sh", Port: 7999, OwnEnv: true, Servers: append([]config.Server{srv("a"), srv("b")}, extra...)}
	s, sup, call := newAPIServer(t, cfg, func(o *Options) { state = o.StateDir })
	for _, name := range []string{"a", "b"} {
		if err := sup.Start(name, supervisor.StartOptions{}); err != nil {
			t.Fatal(err)
		}
		waitView(t, sup, name, "running with its trap set", func(v api.View) bool { return v.Status == api.Running })
	}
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
	t.Parallel()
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
