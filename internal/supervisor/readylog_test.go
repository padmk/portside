package supervisor

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sync/atomic"
	"testing"
	"time"

	"github.com/padmk/portside/internal/api"
	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/paths"
	"github.com/padmk/portside/internal/shim"
	"github.com/padmk/portside/internal/supervisor/loop"
)

func TestHealthNeedsSuccessOrRedirect(t *testing.T) {
	t.Parallel()
	for code, ready := range map[int]bool{200: true, 204: true, 302: true, 401: false, 404: false, 503: false} {
		h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if code == 302 {
				w.Header().Set("Location", "/login")
			}
			w.WriteHeader(code)
		}))
		port := h.Listener.Addr().(*net.TCPAddr).Port
		_, reason := probeReady(t.Context(), port, "/health")
		h.Close()
		if (reason == "") != ready {
			t.Errorf("health answering %d: reason %q, want ready %v", code, reason, ready)
		}
	}
}

// A health check opens one connection, not a bare one before the request:
// servers log those as errors.
func TestHealthCheckOpensOneConnection(t *testing.T) {
	t.Parallel()
	var opened atomic.Int32
	h := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	h.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			opened.Add(1)
		}
	}
	h.Start()
	host, reason := probeReady(t.Context(), h.Listener.Addr().(*net.TCPAddr).Port, "/health")
	h.Close()
	if host != "127.0.0.1" || reason != "" || opened.Load() != 1 {
		t.Errorf("host %q, reason %q, %d connections, want a ready server and 1", host, reason, opened.Load())
	}
}

// startedFor starts web and reports its status after d.
func startedFor(t *testing.T, s *Supervisor, d time.Duration) api.Status {
	t.Helper()
	if err := s.Start("web", StartOptions{}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(d)
	return s.Snapshot(19000)[0].Status
}

func TestReadyLogHoldsStartingUntilTheLine(t *testing.T) {
	t.Parallel()
	s := hookServer(t, "echo booting; sleep 3; echo 'Worker ready'; sleep 60", config.RestartNo, func(sv *config.Server) {
		sv.ReadyLog = `Worker ready$`
	})
	if st := startedFor(t, s, 2*time.Second); st != api.Starting {
		t.Fatalf("status before the line: %s", st)
	}
	if err := s.Start("web", untilReady(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	if st := s.Snapshot(19000)[0].Status; st != api.Running {
		t.Fatalf("status after the line: %s", st)
	}
}

func TestReadyAfterDelaysRunning(t *testing.T) {
	t.Parallel()
	s := hookServer(t, "sleep 60", config.RestartNo, func(sv *config.Server) { sv.ReadyAfter = 3 * time.Second })
	if st := startedFor(t, s, 2*time.Second); st != api.Starting {
		t.Fatalf("status before ready_after: %s", st)
	}
	if err := s.Start("web", untilReady(5*time.Second)); err != nil {
		t.Fatal(err)
	}
}

// A ready_log pattern sees a line as the terminal shows it: without its
// terminal codes and carriage return.
func TestReadyLineMatchSeesThePlainLine(t *testing.T) {
	t.Parallel()
	match := readyLineMatch(regexp.MustCompile(`^Worker ready$`))
	if !match("\x1b[32mWorker ready\x1b[0m\r") {
		t.Fatal("a colored line ending in a carriage return did not match")
	}
	if match("Worker ready not yet\r") {
		t.Fatal("a longer line matched")
	}
}

// An adopted run whose ready line is older than the ready_log wait stays
// ready: the first daemon matched the line and wrote the ready marker, so
// the next daemon serves the run to its dependents and to Ensure.
func TestAdoptedReadyRunServesDependentsWhenItsLineIsOld(t *testing.T) {
	t.Parallel()
	state := stateDir(t)
	dir := t.TempDir()
	cfg := &config.Config{Shell: "sh", Port: 19000, Servers: []config.Server{
		{Name: "web", Cmd: "echo 'Worker ready'; exec sleep 60", Dir: dir, Enabled: true, Restart: config.RestartNo, Stop: time.Second, ReadyLog: `Worker ready$`},
		{Name: "api", Cmd: "exec sleep 60", Dir: dir, Enabled: true, Restart: config.RestartNo, Stop: time.Second, DependsOn: []string{"web"}},
	}}
	first := openAt(cfg, state)
	first.env.Store(os.Environ())
	if err := first.Start("web", untilReady(10*time.Second)); err != nil {
		t.Fatalf("web in the first daemon: %v", err)
	}
	// The first daemon detaches: web keeps running for the next one.
	if _, err := first.h.Ask(soon(), func(w loop.WaiterID) loop.Event { return loop.Shutdown{Waiter: w} }); err != nil {
		t.Fatal(err)
	}
	if err := first.h.Close(soon()); err != nil {
		t.Fatal(err)
	}
	ageRunStart(t, state, 3*time.Minute)

	second := openAt(cfg, state)
	second.env.Store(os.Environ())
	t.Cleanup(func() { second.Shutdown(nil) })
	if err := second.Start("web", untilReady(10*time.Second)); err != nil {
		t.Fatalf("adopted web: %v", err)
	}
	if err := second.Start("api", untilReady(15*time.Second)); err != nil {
		t.Fatalf("dependent api did not start on the adopted web: %v", err)
	}
}

// ageRunStart moves the start time of the only run in state back by by,
// as if the run had started that long ago.
func ageRunStart(t *testing.T, state string, by time.Duration) {
	t.Helper()
	entries, err := os.ReadDir(paths.ShimsDir(state))
	if err != nil || len(entries) != 1 {
		t.Fatalf("run directories: %d, %v; want one", len(entries), err)
	}
	file := filepath.Join(paths.ShimsDir(state), entries[0].Name(), shim.ChildFile)
	var child shim.Child
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &child); err != nil {
		t.Fatal(err)
	}
	child.At = child.At.Add(-by)
	if data, err = json.Marshal(child); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, data, paths.FileMode); err != nil {
		t.Fatal(err)
	}
}
