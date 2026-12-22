package server

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/share"
	"github.com/padmk/portside/internal/signing"
	"github.com/padmk/portside/internal/tailnet"
)

// TestRequestSeesConfigEditedOutside edits the config file the way `add`
// and `rm` do, outside the daemon, and checks that the very next request
// sees the change instead of waiting for the periodic check.
func TestRequestSeesConfigEditedOutside(t *testing.T) {
	t.Parallel()
	dir, state := t.TempDir(), shortStateDir(t)
	path := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(path, []byte("port = 7999\nlogin_env = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	sup := openSupervisor(cfg, state)
	defer sup.Shutdown(nil)
	token := signing.RandomHex(32)
	s := New(Options{Supervisor: sup, Share: share.New(7999, state, tailnet.Preloaded(&tailnet.Status{})),
		ConfigPath: path, StateDir: state, Token: token, Port: 7999})

	// Stopping a server that is not running answers whether the daemon
	// knows the name, without starting anything.
	stop := func(name string) int {
		r := httptest.NewRequest(http.MethodPost, "/api/servers/"+name+"/stop", nil)
		r.Host = "127.0.0.1:7999"
		signing.Sign(r.Header, token, r.Method, r.RequestURI, nil, s.epoch)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w.Code
	}

	port := 0
	if err := config.AddServer(path, config.Spec{Name: "api", Cmd: "sleep 30", Port: &port}); err != nil {
		t.Fatal(err)
	}
	if code := stop("api"); code != http.StatusOK {
		t.Fatalf("right after adding: status %d, want 200", code)
	}
	if err := config.RemoveServer(path, "api"); err != nil {
		t.Fatal(err)
	}
	if code := stop("api"); code != http.StatusNotFound {
		t.Errorf("right after removing: status %d, want 404", code)
	}
}

// A previous daemon's state that cannot be read reaches the clients as a
// config warning, so the servers that were not restored are explained.
func TestUnreadableStateIsAWarning(t *testing.T) {
	t.Parallel()
	state := shortStateDir(t)
	if err := os.WriteFile(filepath.Join(state, "state.json"), []byte(`{"format": 0}`), 0o600); err != nil {
		t.Fatal(err)
	}
	sup := openSupervisor(&config.Config{Shell: "sh", Port: 7999, OwnEnv: true}, state)
	defer sup.Shutdown(nil)
	s := New(Options{Supervisor: sup, Share: share.New(7999, state, tailnet.Preloaded(&tailnet.Status{})),
		StateDir: state, Token: signing.RandomHex(32), Port: 7999})
	got := s.warnings([]string{"from the config"})
	if len(got) != 2 || got[0] != "from the config" || !strings.Contains(got[1], "servers were not restored") {
		t.Fatalf("warnings = %q, want the config's warning and the unreadable state", got)
	}
}
