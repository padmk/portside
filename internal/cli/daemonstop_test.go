package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/padmk/portside/internal/app"
	"github.com/padmk/portside/internal/daemon"
	"github.com/padmk/portside/internal/paths"
	"github.com/padmk/portside/internal/server"
	"github.com/padmk/portside/internal/signing"
	"github.com/padmk/portside/internal/stopmark"
)

// stubDaemon is a signed daemon that holds the state directory's lock and
// answers every request with ok, but for /api/shutdown, which onShutdown
// answers when set.
type stubDaemon struct {
	token      string
	onShutdown func() (status int, body string)
}

func (d *stubDaemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reply := func(status int, body []byte) {
		signing.ProveReply(w.Header(), r.Header, d.token, strings.Repeat("7", 32), status, body)
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}
	switch r.URL.Path {
	case "/api/health":
		body, _ := json.Marshal(server.Health{App: app.ID, Version: "0.12.2", API: server.APIVersion, PID: os.Getpid(), StartedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)})
		reply(http.StatusOK, body)
		return
	case "/api/state":
		reply(http.StatusOK, []byte(`{"servers":[]}`))
		return
	}
	if r.URL.Path == "/api/shutdown" && d.onShutdown != nil {
		status, body := d.onShutdown()
		reply(status, []byte(body))
		return
	}
	reply(http.StatusOK, []byte(`{"ok":true}`))
}

// serveStub runs d as the daemon of state on port: it writes the token and
// holds daemon.lock until the test ends.
func serveStub(t *testing.T, state string, port int, d *stubDaemon) {
	t.Helper()
	d.token = signing.RandomHex(32)
	if err := os.WriteFile(filepath.Join(state, paths.TokenName), []byte(d.token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	lock, err := os.Create(filepath.Join(state, paths.LockName))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lock.Close() })
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: d}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
}

// A refused `daemon stop` that wrote the marker removes it, so nothing
// keeps the daemon that runs on from running again.
func TestRefusedDetachRemovesItsOwnMarker(t *testing.T) {
	cfg, state, port := isolateDaemon(t)
	serveStub(t, state, port, &stubDaemon{onShutdown: func() (int, string) {
		return http.StatusInternalServerError, `{"error":"refused"}`
	}})
	e, _, _ := testEnv(cfg)
	if err := cmdDaemon(e, []string{"stop"}); err == nil {
		t.Fatal("daemon stop succeeded though the daemon refused")
	}
	if m := stopmark.Read(); m != stopmark.None {
		t.Fatalf("the marker is %s after a refused detach, want none", m)
	}
}

// `daemon restart` after `daemon stop` is an explicit start: the detach
// marker is gone before it kicks the login service, so the daemon the
// service starts serves.
func TestRestartClearsADetachBeforeTheService(t *testing.T) {
	cfg, _, port := isolateDaemon(t)
	if err := os.WriteFile(cfg, fmt.Appendf(nil, "port = %d\n", port), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := stopmark.MarkDetach(); err != nil {
		t.Fatal(err)
	}
	errc := make(chan error, 1)
	seen := stopmark.None
	oldOwns, oldRunning, oldRestart := serviceOwns, serviceRunning, restartService
	serviceOwns = func(string) bool { return true }
	serviceRunning = func() bool { return false }
	restartService = func() error {
		seen = stopmark.Read()
		_ = stopmark.ClearForStart() // so the check below fails fast instead of waiting
		go func() { errc <- daemon.Run(cfg) }()
		return nil
	}
	t.Cleanup(func() { serviceOwns, serviceRunning, restartService = oldOwns, oldRunning, oldRestart })
	e, out, _ := testEnv(cfg)
	if err := cmdDaemon(e, []string{"restart"}); err != nil {
		t.Fatalf("restart: %v", err)
	}
	if seen != stopmark.None {
		t.Errorf("the login service was kicked with the marker %s, want none", seen)
	}
	if !strings.Contains(out.String(), "restarted by the login service") {
		t.Errorf("output %q", out)
	}
	if err := cmdDaemon(e, []string{"stop"}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-errc:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the daemon did not stop")
	}
}

// lockProbe is an output that records, at its first write, whether
// daemon.lock was held.
type lockProbe struct {
	path string
	held *bool
}

func (p lockProbe) Write(b []byte) (int, error) {
	if !*p.held {
		*p.held = paths.LockHeld(p.path)
	}
	return len(b), nil
}

// `daemon stop --all` prints its verdict while it still holds
// daemon.lock: no daemon can start between the verdict and the print.
func TestStopAllPrintsItsVerdictUnderTheLock(t *testing.T) {
	cfg, state, _ := isolateDaemon(t)
	shortStopAll(t, 5*time.Second)
	held := false
	e, _, stderr := testEnv(cfg)
	e.out = lockProbe{path: filepath.Join(state, paths.LockName), held: &held}
	if err := cmdDaemon(e, []string{"stop", "--all"}); err != nil {
		t.Fatalf("stop --all: %v\n%s", err, stderr)
	}
	if !held {
		t.Fatal("stop --all printed its verdict after it released daemon.lock")
	}
}

var _ io.Writer = lockProbe{}
