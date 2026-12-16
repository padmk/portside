package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/padmk/portside/internal/api"
	"github.com/padmk/portside/internal/app"
	"github.com/padmk/portside/internal/client"
	"github.com/padmk/portside/internal/paths"
	"github.com/padmk/portside/internal/signing"
)

// isolateDaemon points the config, state directory and daemon port at
// temporary values, so nothing reaches the account's real daemon.
func isolateDaemon(t *testing.T) (cfg, state string, port int) {
	t.Helper()
	dir := t.TempDir()
	cfg = filepath.Join(dir, app.ID+".toml")
	state = filepath.Join(dir, "state")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	port = freePort(t)
	t.Setenv("HOME", dir)
	t.Setenv(app.Env("CONFIG"), cfg)
	t.Setenv(app.Env("STATE_DIR"), state)
	t.Setenv(app.Env("PORT"), strconv.Itoa(port))
	return cfg, state, port
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func testEnv(cfg string) (*env, *bytes.Buffer, *bytes.Buffer) {
	var out, errOut bytes.Buffer
	return &env{ctx: context.Background(), cfgPath: cfg, out: &out, errOut: &errOut}, &out, &errOut
}

func exitCode(err error) int {
	var se silentError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &se):
		return se.code
	}
	return 1
}

func TestDaemonInfoNoStart(t *testing.T) {
	tests := []struct {
		name       string
		config     *string // nil: no config file
		wantCode   int
		wantCfgErr bool
	}{
		{"no config file", nil, infoNotRunning, false},
		{"valid config", new("port = 7999\n"), infoNotRunning, false},
		{"config does not load", new("port = \"not a number\n[servers.x\n"), infoConfigError, true},
		{"invalid server", new("[servers.web]\nport = 3000\n"), infoConfigError, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, state, port := isolateDaemon(t)
			if tt.config != nil {
				if err := os.WriteFile(cfg, []byte(*tt.config), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			e, out, _ := testEnv(cfg)
			err := cmdDaemon(e, []string{"info", "--no-start"})
			if got := exitCode(err); got != tt.wantCode {
				t.Fatalf("exit %d (%v), want %d", got, err, tt.wantCode)
			}
			var info map[string]any
			if err := json.Unmarshal(out.Bytes(), &info); err != nil {
				t.Fatalf("stdout is not JSON: %v\n%s", err, out)
			}
			if info["running"] != false || info["config"] != cfg || info["stateDir"] != state || info["cli"] != app.Version {
				t.Errorf("info = %v", info)
			}
			if _, ok := info["error"].(string); !ok {
				t.Errorf("info lacks error: %v", info)
			}
			if msg, ok := info["configError"].(string); ok != tt.wantCfgErr || (ok && msg == "") {
				t.Errorf("configError = %v, want present %v", info["configError"], tt.wantCfgErr)
			}
			// Nothing was started.
			if conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 200*time.Millisecond); err == nil {
				conn.Close()
				t.Error("a daemon listens after info --no-start")
			}
			if _, err := os.Stat(filepath.Join(state, paths.LockName)); err == nil {
				t.Error("a daemon took the state lock after info --no-start")
			}
		})
	}
}

// fakeHealth answers /api/health like a daemon from before verified
// requests: with its identity and no proof. It records every other request.
type fakeHealth struct {
	version string
	pid     int
	mu      sync.Mutex
	reqs    []string
}

func (f *fakeHealth) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/health" {
		version := f.version
		if version == "" {
			version = "0.0.1-old"
		}
		_ = json.NewEncoder(w).Encode(api.Daemon{App: app.ID, Version: version, PID: f.pid})
		return
	}
	f.mu.Lock()
	f.reqs = append(f.reqs, r.Method+" "+r.URL.Path)
	f.mu.Unlock()
	w.WriteHeader(http.StatusUnauthorized)
}

func (f *fakeHealth) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.reqs...)
}

// serveHealth serves f on 127.0.0.1:port in this process.
func serveHealth(t *testing.T, port int, f *fakeHealth) {
	t.Helper()
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: f}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
}

func TestDaemonInfoUnverified(t *testing.T) {
	cfg, _, port := isolateDaemon(t)
	f := &fakeHealth{pid: 4242}
	serveHealth(t, port, f)
	e, out, _ := testEnv(cfg)
	if err := cmdDaemon(e, []string{"info", "--no-start"}); err != nil {
		t.Fatalf("info: %v", err)
	}
	var info map[string]any
	if err := json.Unmarshal(out.Bytes(), &info); err != nil {
		t.Fatal(err)
	}
	if info["running"] != true || info["verified"] != false || info["version"] != "0.0.1-old" || info["port"] != float64(port) {
		t.Errorf("info = %v, want running, unverified, the claimed version", info)
	}
	if got := f.requests(); len(got) != 0 {
		t.Errorf("requests beyond the handshake: %v", got)
	}
}

// With a config that does not load, an unproven reply on the guessed port
// is not this daemon: the app gets the config error, not a restart offer.
func TestDaemonInfoUnverifiedWithConfigError(t *testing.T) {
	cfg, _, port := isolateDaemon(t)
	if err := os.WriteFile(cfg, []byte("root = \"a\"\nroot = \"b\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	serveHealth(t, port, &fakeHealth{pid: 4242})
	e, out, _ := testEnv(cfg)
	err := cmdDaemon(e, []string{"info", "--no-start"})
	if got := exitCode(err); got != infoConfigError {
		t.Fatalf("exit %d (%v), want %d", got, err, infoConfigError)
	}
	var info map[string]any
	if err := json.Unmarshal(out.Bytes(), &info); err != nil {
		t.Fatal(err)
	}
	if info["running"] != false || info["configError"] == nil {
		t.Errorf("info = %v, want not running with configError", info)
	}
}

func TestRestartRefusesNewerDaemon(t *testing.T) {
	defer func(v string) { app.Version = v }(app.Version)
	app.Version = "0.3.1"
	if err := refuseDowngrade(client.Health{Daemon: api.Daemon{Version: "0.4.3"}}); err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Errorf("newer daemon: %v, want a refusal", err)
	}
	for _, v := range []string{"0.3.1", "0.2.0", "dev"} {
		if err := refuseDowngrade(client.Health{Daemon: api.Daemon{Version: v}}); err != nil {
			t.Errorf("daemon %s: %v", v, err)
		}
	}
}

// handoffDaemon stands in for a daemon that upgrades in place while it is
// asked to stop: the first instance accepts the stop request but
// re-executes before the stop takes effect; the replacement holds the
// inherited lock and does not answer while it starts (health checks time
// out), then answers with a new start time. Only a stop request to the
// replacement releases the lock.
type handoffDaemon struct {
	token string
	lock  *os.File

	mu        sync.Mutex
	instance  int // 0: the old daemon, 1: the replacement starting, 2: the replacement serving
	shutdowns []int
	released  time.Time
}

func (d *handoffDaemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	instance := d.instance
	d.mu.Unlock()
	if instance == 1 {
		// The sockets carried over, so the request waits unanswered.
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
		return
	}
	epoch := strings.Repeat(strconv.Itoa(instance), 32)
	reply := func(body []byte) {
		signing.ProveReply(w.Header(), r.Header, d.token, epoch, http.StatusOK, body)
		_, _ = w.Write(body)
	}
	switch r.URL.Path {
	case "/api/health":
		started := time.Date(2026, 1, 1, 0, 0, instance, 0, time.UTC)
		body, _ := json.Marshal(api.Daemon{App: app.ID, Version: app.Version, API: api.APIVersion, PID: os.Getpid(), StartedAt: started})
		reply(body)
	case "/api/shutdown":
		reply([]byte(`{"ok":true}`))
		d.mu.Lock()
		d.shutdowns = append(d.shutdowns, instance)
		d.mu.Unlock()
		if instance == 0 {
			d.setInstance(1)
			time.AfterFunc(2500*time.Millisecond, func() { d.setInstance(2) })
			return
		}
		time.AfterFunc(300*time.Millisecond, func() {
			d.mu.Lock()
			defer d.mu.Unlock()
			if d.released.IsZero() {
				d.released = time.Now()
				d.lock.Close()
			}
		})
	}
}

func (d *handoffDaemon) setInstance(n int) {
	d.mu.Lock()
	d.instance = n
	d.mu.Unlock()
}

// TestStopFollowsUpgradeInPlace checks that `daemon stop` reports success
// only once no daemon holds the state directory's lock: a stop that meets
// an upgrade in place waits for the replacement and asks it to stop too.
func TestStopFollowsUpgradeInPlace(t *testing.T) {
	cfg, state, port := isolateDaemon(t)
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
	d := &handoffDaemon{token: token, lock: lock}
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: d}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	e, out, _ := testEnv(cfg)
	err = cmdDaemon(e, []string{"stop"})
	returned := time.Now()
	if err != nil {
		t.Fatalf("daemon stop: %v", err)
	}
	d.mu.Lock()
	shutdowns, released := d.shutdowns, d.released
	d.mu.Unlock()
	if released.IsZero() || returned.Before(released) {
		t.Fatalf("daemon stop reported %q while the replacement still held the lock (stop requests to instances %v)", strings.TrimSpace(out.String()), shutdowns)
	}
	if len(shutdowns) != 2 || shutdowns[0] != 0 || shutdowns[1] != 2 {
		t.Errorf("stop requests went to instances %v, want the old daemon and then its replacement", shutdowns)
	}
	if !strings.Contains(out.String(), "daemon stopped") {
		t.Errorf("output %q", out)
	}
	if _, err := os.Stat(filepath.Join(state, "stopped")); err != nil {
		t.Errorf("no stop marker after the stop: %v", err)
	}
}

func TestRestartRefusesUnverifiedNewerDaemon(t *testing.T) {
	defer func(v string) { app.Version = v }(app.Version)
	app.Version = "0.3.1"
	cfg, state, port := isolateDaemon(t)
	serveHealth(t, port, &fakeHealth{pid: 4242, version: "0.4.3"})
	e, _, _ := testEnv(cfg)
	c := client.New(port)
	if err := handOverToService(e, c); err != nil {
		t.Fatalf("a foreign listener without our state lock must not block installation: %v", err)
	}
	lock, err := os.Create(filepath.Join(state, paths.LockName))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lock.Close() })
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	unreachable := client.New(freePort(t))
	for _, call := range []func() error{
		func() error { return handOverToService(e, unreachable) },
		func() error { return daemonRestart(e, unreachable) },
	} {
		if err := call(); err == nil || !strings.Contains(err.Error(), "cannot check the running daemon version") {
			t.Errorf("unreachable daemon with held lock: %v, want version check failure", err)
		}
	}
	for _, call := range []func() error{
		func() error { return handOverToService(e, c) },
		func() error { return daemonRestart(e, c) },
		func() error { return stopForRestart(e, c) },
	} {
		if err := call(); err == nil || !strings.Contains(err.Error(), "downgrades are not supported") {
			t.Errorf("restart: %v, want downgrade refusal", err)
		}
	}
}
