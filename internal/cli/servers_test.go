package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/padmk/portside/internal/api"
	"github.com/padmk/portside/internal/app"
	"github.com/padmk/portside/internal/client"
	"github.com/padmk/portside/internal/paths"
	"github.com/padmk/portside/internal/signing"
)

// After a bulk action, only a lost connection to the daemon reads as the
// daemon stopping; a state answer the command cannot read is an error.
func TestBulkReportsOnlyALostConnectionAsAStoppingDaemon(t *testing.T) {
	lost := errors.New("connection reset")
	for _, tc := range []struct {
		name  string
		state func() ([]byte, error)
		check func(error, string) bool
	}{
		{"unreadable state", func() ([]byte, error) { return []byte(`{"servers":false}`), nil },
			func(err error, _ string) bool { return err != nil && strings.Contains(err.Error(), "unmarshal") }},
		{"lost connection", func() ([]byte, error) { return nil, lost },
			func(err error, stderr string) bool {
				return err == nil && strings.Contains(stderr, "stopping or has stopped")
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv(app.Env("PORT"), "17999")
			t.Setenv(app.Env("STATE_DIR"), dir)
			token, epoch := signing.RandomHex(32), signing.NewEpoch()
			if err := os.WriteFile(filepath.Join(dir, paths.TokenName), []byte(token+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			old := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = old })
			http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				var data []byte
				switch r.URL.Path {
				case "/api/health":
					data = []byte(`{"app":"` + app.ID + `","version":"` + app.Version + `"}`)
				case "/api/bulk":
					data = []byte(`{"results":[{"name":"web"}]}`)
				case "/api/state":
					var err error
					if data, err = tc.state(); err != nil {
						return nil, err
					}
				default:
					return nil, errors.New("unexpected path " + r.URL.Path)
				}
				w := httptest.NewRecorder()
				signing.ProveReply(w.Header(), r.Header, token, epoch, http.StatusOK, data)
				_, _ = w.Write(data)
				return w.Result(), nil
			})
			e, _, stderr := testEnv(filepath.Join(dir, "config.toml"))
			if err := cmdUp(e, []string{"web"}); !tc.check(err, stderr.String()) {
				t.Fatalf("up: %v, stderr %q", err, stderr.String())
			}
		})
	}
}

// `up --wait` sends one bulk request that waits, and prints each target
// the daemon answered ready from that answer: no second request selects
// the targets again.
func TestUpWaitIsOneBulkRequest(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(app.Env("PORT"), "17999")
	t.Setenv(app.Env("STATE_DIR"), dir)
	token, epoch := signing.RandomHex(32), signing.NewEpoch()
	if err := os.WriteFile(filepath.Join(dir, paths.TokenName), []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	var bulkBody []byte
	var seen []string
	http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		seen = append(seen, r.URL.Path)
		var data []byte
		switch r.URL.Path {
		case "/api/health":
			data = []byte(`{"app":"` + app.ID + `","version":"` + app.Version + `","api":4}`)
		case "/api/bulk":
			bulkBody, _ = io.ReadAll(r.Body)
			data = []byte(`{"results":[{"name":"migrate","server":{"name":"migrate","oneshot":true}},{"name":"api","error":"api: dependency migrate failed: exited with code 3"}]}`)
		case "/api/state":
			data = []byte(`{"daemon":{"api":4},"servers":[{"name":"migrate","oneshot":true},{"name":"api"},{"name":"other"}]}`)
		default:
			return nil, errors.New("unexpected path " + r.URL.Path)
		}
		w := httptest.NewRecorder()
		signing.ProveReply(w.Header(), r.Header, token, epoch, http.StatusOK, data)
		_, _ = w.Write(data)
		return w.Result(), nil
	})
	e, stdout, stderr := testEnv(filepath.Join(dir, "config.toml"))
	err := cmdUp(e, []string{"--wait", "backend"})
	if exitCode(err) != 1 {
		t.Fatalf("up --wait = %v, want exit 1 for api", err)
	}
	var body struct {
		Wait    bool   `json:"wait"`
		Timeout string `json:"timeout"`
	}
	if json.Unmarshal(bulkBody, &body) != nil || !body.Wait || body.Timeout == "" {
		t.Fatalf("bulk body %s, want wait with a timeout", bulkBody)
	}
	for _, p := range seen {
		if strings.HasSuffix(p, "/ensure") {
			t.Fatalf("up --wait sent %s", p)
		}
	}
	if out := stdout.String(); !strings.Contains(out, "migrate") || !strings.Contains(out, "done") || strings.Contains(out, "other") || strings.Contains(out, "api ") {
		t.Errorf("stdout %q, want migrate done only", out)
	}
	if !strings.Contains(stderr.String(), "api: api: dependency migrate failed") {
		t.Errorf("stderr %q, want api's failure", stderr.String())
	}
}

// `up --wait` and `restart --wait` print from the bulk answer alone: once
// the daemon answered every target ready, a state request that would fail
// changes nothing.
func TestWaitPrintsFromTheBulkAnswer(t *testing.T) {
	for _, tc := range []struct {
		action string
		cmd    func(*env, []string) error
	}{{"start", cmdUp}, {"restart", cmdRestart}} {
		t.Run(tc.action, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv(app.Env("PORT"), "17999")
			t.Setenv(app.Env("STATE_DIR"), dir)
			token, epoch := signing.RandomHex(32), signing.NewEpoch()
			if err := os.WriteFile(filepath.Join(dir, paths.TokenName), []byte(token+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			old := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = old })
			http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				var data []byte
				switch r.URL.Path {
				case "/api/health":
					data = []byte(`{"app":"` + app.ID + `","version":"` + app.Version + `","api":4}`)
				case "/api/bulk":
					data = []byte(`{"results":[{"name":"web","server":{"name":"web","url":"http://localhost:3000"}}]}`)
				default:
					return nil, errors.New("unexpected request " + r.URL.Path)
				}
				w := httptest.NewRecorder()
				signing.ProveReply(w.Header(), r.Header, token, epoch, http.StatusOK, data)
				_, _ = w.Write(data)
				return w.Result(), nil
			})
			e, stdout, stderr := testEnv(filepath.Join(dir, "config.toml"))
			if err := tc.cmd(e, []string{"--wait", "web"}); err != nil {
				t.Fatalf("%s --wait = %v, stderr %q", tc.action, err, stderr.String())
			}
			if out := stdout.String(); !strings.Contains(out, "web") || !strings.Contains(out, "http://localhost:3000") {
				t.Errorf("stdout %q, want web's address", out)
			}
		})
	}
}

// `up --wait` against a daemon older than MinAPI, which would ignore the
// wait and answer before readiness, fails before anything starts.
func TestUpWaitRefusesAnOlderDaemon(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(app.Env("PORT"), "17999")
	t.Setenv(app.Env("STATE_DIR"), dir)
	token, epoch := signing.RandomHex(32), signing.NewEpoch()
	if err := os.WriteFile(filepath.Join(dir, paths.TokenName), []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/api/health" {
			return nil, errors.New("unexpected request " + r.URL.Path)
		}
		data := []byte(`{"app":"` + app.ID + `","version":"0.12.2"}`)
		w := httptest.NewRecorder()
		signing.ProveReply(w.Header(), r.Header, token, epoch, http.StatusOK, data)
		_, _ = w.Write(data)
		return w.Result(), nil
	})
	e, _, _ := testEnv(filepath.Join(dir, "config.toml"))
	var older *api.OlderAPIError
	if err := cmdUp(e, []string{"--wait", "web"}); !errors.As(err, &older) {
		t.Fatalf("up --wait = %v, want the older-daemon error", err)
	}
}

// The connected computer runs the request. The relay's API version says
// nothing about whether that computer understands --wait.
func TestWaitChecksTheTargetComputer(t *testing.T) {
	cfg, state, _ := isolateDaemon(t)
	token, epoch := signing.RandomHex(32), signing.NewEpoch()
	if err := os.WriteFile(filepath.Join(state, paths.TokenName), []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	for _, tt := range []struct {
		name        string
		local, peer int
	}{
		{"older peer", 4, 3},
		{"older relay", 3, 4},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bulkSent := false
			health := func(version int) string {
				return fmt.Sprintf(`{"app":%q,"api":%d}`, app.ID, version)
			}
			http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				var reply string
				switch r.URL.Path {
				case "/api/health":
					reply = health(tt.local)
				case "/api/remote":
					reply = `{"connection":{"peer":{"name":"box","dnsName":"box.test"}}}`
				case "/api/peer/box.test/health":
					reply = health(tt.peer)
				case "/api/peer/box.test/bulk":
					bulkSent = true
					reply = `{"results":[{"name":"web","server":{"name":"web"}}]}`
				default:
					return nil, errors.New("unexpected request " + r.URL.Path)
				}
				w := httptest.NewRecorder()
				signing.ProveReply(w.Header(), r.Header, token, epoch, http.StatusOK, []byte(reply))
				_, _ = io.WriteString(w, reply)
				return w.Result(), nil
			})
			e, stdout, _ := testEnv(cfg)
			e.on = "box"
			err := cmdRestart(e, []string{"--wait", "web"})
			var older *api.OlderAPIError
			if tt.peer < api.MinAPI {
				if bulkSent || !errors.As(err, &older) || older.API != tt.peer {
					t.Fatalf("older peer: sent bulk=%t, err=%v", bulkSent, err)
				}
			} else if err != nil || !bulkSent || !strings.Contains(stdout.String(), "web") {
				t.Fatalf("current peer: sent bulk=%t, output=%q, err=%v", bulkSent, stdout, err)
			}
		})
	}
}

func TestWaitNeedsAReadyViewForEachSuccessfulTarget(t *testing.T) {
	e, _, _ := testEnv(t.TempDir() + "/c.toml")
	if err := reportReady(e, api.BulkReply{}, false); err != nil {
		t.Errorf("no targets: %v", err)
	}
	res := api.BulkReply{Results: []api.BulkResult{{Name: "web"}}}
	if err := reportReady(e, res, false); err == nil {
		t.Fatal("reported success without a ready view for web")
	}
}

// A Stop whose server ended but whose intent could not be saved says the
// server stopped, as a warning; a held port gets the hint; other failures
// stay failures.
func TestFailureLineReadsCodes(t *testing.T) {
	e, _, _ := testEnv(t.TempDir() + "/c.toml")
	msg := "stopped, but the daemon could not save that it should stay stopped: disk full"
	if got := failureLine(e, api.BulkResult{Name: "web", Error: msg, Code: client.CodeNotSaved}); got != "! web "+msg {
		t.Errorf("stop not saved: %q", got)
	}
	if got := failureLine(e, api.BulkResult{Name: "web", Error: "port is in use by another process: node", Code: client.CodePortBusy}); got != "✗ web: port is in use by another process: node"+portHint {
		t.Errorf("port busy: %q", got)
	}
	if got := failureLine(e, api.BulkResult{Name: "web", Error: msg}); got != "✗ web: "+msg {
		t.Errorf("failure: %q", got)
	}
}
