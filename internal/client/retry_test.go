package client

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/padmk/portside/internal/app"
	"github.com/padmk/portside/internal/paths"
	"github.com/padmk/portside/internal/signing"
	"github.com/padmk/portside/internal/stopmark"
)

// restarting is a daemon that restarts: its state directory's lock is
// held, the port the client starts with refuses connections, and the
// daemon proves itself with the token once it serves.
type restarting struct {
	state string
	token string
	f     *fakeDaemon
}

func newRestarting(t *testing.T) *restarting {
	t.Helper()
	state := t.TempDir()
	t.Setenv(app.Env("STATE_DIR"), state)
	token := signing.RandomHex(32)
	if err := os.WriteFile(filepath.Join(state, paths.TokenName), []byte(token+"\n"), 0o600); err != nil {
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
	return &restarting{state: state, token: token, f: &fakeDaemon{key: token, epoch: signing.NewEpoch()}}
}

// closedPort returns a loopback port nothing listens on.
func closedPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	return port
}

// serve serves the daemon on port (0 for any), with h in front of its
// routes when h is not nil, and returns the port.
func (d *restarting) serve(t *testing.T, port int, h func(http.ResponseWriter, *http.Request) bool) int {
	t.Helper()
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	routes := d.f.handler(d.token)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h != nil && h(w, r) {
			return
		}
		routes.ServeHTTP(w, r)
	}))
	srv.Listener.Close()
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	return ln.Addr().(*net.TCPAddr).Port
}

// moved records port as the one the daemon listens on now.
func (d *restarting) moved(t *testing.T, port int) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(d.state, paths.PortName), []byte(strconv.Itoa(port)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A request sent again after a refused connection carries a deadline: a
// daemon that accepts it and then stalls does not hold the caller forever.
func TestRetriedRequestHasADeadline(t *testing.T) {
	d := newRestarting(t)
	stall := make(chan struct{})
	d.moved(t, d.serve(t, 0, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/api/state" {
			<-stall
			return true
		}
		return false
	}))
	// Registered after the server, so it runs first: the server's close
	// waits for the stalled handler.
	t.Cleanup(func() { close(stall) })
	old := retriedWait
	retriedWait = 300 * time.Millisecond
	t.Cleanup(func() { retriedWait = old })
	c := New(closedPort(t))
	done := make(chan error, 1)
	go func() { done <- c.Do(context.Background(), http.MethodGet, "/api/state", nil, nil) }()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Do = %v, want the retried request's deadline", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the retried request had no deadline: Do still waits after 5 s")
	}
}

// A read-only caller (Running, as a read-only MCP server uses it) waits out
// a refused connection while the daemon restarts on the same port, within
// the bounded wait, instead of reporting it unreachable.
func TestRunningWaitsForARestartingDaemon(t *testing.T) {
	d := newRestarting(t)
	port := closedPort(t)
	go func() {
		time.Sleep(400 * time.Millisecond)
		d.serve(t, port, nil)
	}()
	h, err := New(port).Running(context.Background())
	if err != nil || !h.Verified {
		t.Fatalf("Running = %+v, %v; want the daemon once it serves again", h, err)
	}
}

// Parallel calls on one client, as an MCP session makes them, follow a
// daemon that moved to another port without racing on the address (run
// with -race).
func TestParallelCallsFollowTheDaemonSafely(t *testing.T) {
	d := newRestarting(t)
	d.moved(t, d.serve(t, 0, nil))
	c := New(closedPort(t))
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if i%2 == 0 {
				_, err := c.Running(ctx)
				errs <- err
				return
			}
			errs <- c.Do(ctx, http.MethodGet, "/api/state", nil, nil)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("call: %v", err)
		}
	}
	if got, want := c.Port(), LivePort(); got != want {
		t.Errorf("client port %d, want the daemon's %d", got, want)
	}
}

// Between two daemons of a restart no daemon holds the lock for a moment:
// a read-only caller bridges that gap too, and still reports a daemon
// that is gone after a short bounded wait.
func TestRunningBridgesTheHandoverBetweenDaemons(t *testing.T) {
	state := t.TempDir()
	t.Setenv(app.Env("STATE_DIR"), state)
	token := signing.RandomHex(32)
	if err := os.WriteFile(filepath.Join(state, paths.TokenName), []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	d := &restarting{state: state, token: token, f: &fakeDaemon{key: token, epoch: signing.NewEpoch()}}
	port := closedPort(t)
	go func() {
		time.Sleep(200 * time.Millisecond)
		d.serve(t, port, nil)
	}()
	if h, err := New(port).Running(context.Background()); err != nil || !h.Verified {
		t.Fatalf("Running = %+v, %v; want the next daemon", h, err)
	}
	began := time.Now()
	_, err := New(closedPort(t)).Running(context.Background())
	if took := time.Since(began); !errors.Is(err, ErrNotRunning) || took > handoverWait+time.Second {
		t.Fatalf("Running with no daemon = %v after %v, want not running within the handover wait", err, took)
	}
}

func TestRestartKeepsLaterStop(t *testing.T) {
	t.Setenv(app.Env("STATE_DIR"), t.TempDir())
	for _, k := range sandboxEnv {
		t.Setenv(k, "")
	}
	old := launchDaemon
	launchDaemon = func(context.Context) (<-chan error, error) {
		t.Fatal("restart launched a daemon after a stop")
		return nil, nil
	}
	t.Cleanup(func() { launchDaemon = old })

	c := New(closedPort(t))
	for _, mark := range []func() error{stopmark.MarkDetach, stopmark.MarkAll} {
		if err := mark(); err != nil {
			t.Fatal(err)
		}
		kind := stopmark.Read()
		if _, err := c.EnsureRestarted(t.Context()); err == nil || stopmark.Read() != kind {
			t.Fatalf("restart with %s: err=%v, marker=%s", kind, err, stopmark.Read())
		}
	}
}

// Ensure's wait for a daemon it started ends with its context: a caller
// that gives up is not held for the whole start-up bound.
func TestEnsureWaitHonoursItsContext(t *testing.T) {
	t.Setenv(app.Env("STATE_DIR"), t.TempDir())
	for _, k := range sandboxEnv {
		t.Setenv(k, "")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close() // nothing answers there
	old := launchDaemon
	launchDaemon = func(context.Context) (<-chan error, error) { return make(chan error), nil } // a daemon that never comes up
	t.Cleanup(func() { launchDaemon = old })

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	began := time.Now()
	_, err = New(port).Ensure(ctx)
	if took := time.Since(began); took > 2*time.Second {
		t.Errorf("Ensure returned %v after its context ended, after %v", err, took)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Ensure returned %v, want its context's end", err)
	}
}

// A request that ended before a daemon was needed starts none and leaves a
// deliberate stop in place.
func TestAnEndedRequestStartsNoDaemon(t *testing.T) {
	t.Setenv(app.Env("STATE_DIR"), t.TempDir())
	for _, k := range sandboxEnv {
		t.Setenv(k, "")
	}
	old := launchDaemon
	launchDaemon = func(context.Context) (<-chan error, error) {
		t.Error("an ended request launched a daemon")
		return nil, nil
	}
	t.Cleanup(func() { launchDaemon = old })
	if err := stopmark.MarkDetach(); err != nil {
		t.Fatal(err)
	}
	kind := stopmark.Read()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := New(closedPort(t)).Ensure(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("Ensure returned %v, want its context's end", err)
	}
	if got := stopmark.Read(); got != kind {
		t.Errorf("the stop marker is %q after an ended request, want %q", got, kind)
	}
}
