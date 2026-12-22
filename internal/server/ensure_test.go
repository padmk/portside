package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/padmk/portside/internal/config"
)

// ensureWeb asks the API to ensure web with the timeout and returns the
// status, the error text and how long the call took.
func ensureWeb(t *testing.T, cfg *config.Config, timeout string) (int, string, time.Duration) {
	t.Helper()
	_, call := apiServer(t, cfg)
	began := time.Now()
	code, body := call(http.MethodPost, "/api/servers/web/ensure", `{"timeout":"`+timeout+`"}`)
	took := time.Since(began)
	var out struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(body, &out)
	return code, out.Error, took
}

// A command that exits at once fails the ensure at once, with its exit and
// its last output, and does not wait out the timeout or the restarts.
func TestEnsureFailsAtOnceWithExitAndOutput(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{Shell: "sh", Port: 7999, OwnEnv: true, Servers: []config.Server{{
		Name: "web", Dir: t.TempDir(), Enabled: true, Restart: config.RestartOnFailure, Stop: time.Second,
		Cmd: `echo boom; exit 3`,
	}}}
	code, msg, took := ensureWeb(t, cfg, "30s")
	if took > 10*time.Second {
		t.Fatalf("ensure answered after %v, want at once", took)
	}
	if code == http.StatusOK || !strings.Contains(msg, "exited with code 3") || !strings.Contains(msg, "boom") {
		t.Fatalf("ensure answered %d %q, want the exit and the output", code, msg)
	}
}

// A server that becomes ready answers the ensure with success.
func TestEnsureSucceedsWhenTheServerIsReady(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{Shell: "sh", Port: 7999, OwnEnv: true, Servers: []config.Server{{
		Name: "web", Dir: t.TempDir(), Enabled: true, Restart: config.RestartNo, Stop: time.Second,
		Cmd: `exec sleep 60`,
	}}}
	if code, msg, took := ensureWeb(t, cfg, "30s"); code != http.StatusOK {
		t.Fatalf("ensure answered %d %q after %v, want ready", code, msg, took)
	}
}

// The start and the wait share the request's timeout: a server that never
// becomes ready is given up on at that timeout, not after it again.
func TestEnsureGivesUpAtItsOneTimeout(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{Shell: "sh", Port: 7999, OwnEnv: true, Servers: []config.Server{{
		Name: "web", Dir: t.TempDir(), Enabled: true, Restart: config.RestartNo, Stop: time.Second,
		Cmd: `exec sleep 60`, ReadyLog: `never printed`,
	}}}
	code, msg, took := ensureWeb(t, cfg, "2s")
	if code == http.StatusOK || took < 2*time.Second || took > 5*time.Second {
		t.Fatalf("ensure answered %d %q after %v, want a give-up at 2 s", code, msg, took)
	}
}

// An ensure from another checkout spends its one timeout on finding the
// checkout too: a git that does not answer is given up on at the
// request's deadline, not after it.
func TestEnsureFromACheckoutKeepsItsOneTimeout(t *testing.T) {
	t.Parallel()
	for name, script := range map[string]string{
		"git does not answer":                  "exec sleep 5",
		"a child of git keeps its output open": "sleep 5 & echo /x",
	} {
		t.Run(name, func(t *testing.T) { testCheckoutTimeout(t, script) })
	}
}

func testCheckoutTimeout(t *testing.T, script string) {
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Shell: "sh", Port: 7999, OwnEnv: true, PathPrepend: []string{bin}, Servers: []config.Server{{
		Name: "web", Dir: t.TempDir(), Enabled: true, Restart: config.RestartNo, Stop: time.Second,
		Cmd: `exec sleep 60`,
	}}}
	_, call := apiServer(t, cfg)
	began := time.Now()
	code, body := call(http.MethodPost, "/api/servers/web/ensure", `{"timeout":"300ms","dir":"`+t.TempDir()+`"}`)
	took := time.Since(began)
	if code == http.StatusOK || took > 1500*time.Millisecond {
		t.Fatalf("ensure answered %d %s after %v, want a failure at its 300 ms timeout", code, body, took)
	}
	if !strings.Contains(string(body), "timeout") {
		t.Errorf("ensure answered %s, want the timeout named", body)
	}
}
