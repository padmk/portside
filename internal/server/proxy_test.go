package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/remote"
	"github.com/padmk/portside/internal/share"
	"github.com/padmk/portside/internal/signing"
	"github.com/padmk/portside/internal/tailnet"
)

// <name>.localhost of a local server without a port says so instead of
// claiming there is no such server; a server name nobody has is unknown.
// With no remote computer connected, neither reaches another computer.
func TestLocalhostNameOfAServerWithoutAPort(t *testing.T) {
	t.Parallel()
	state := shortStateDir(t)
	cfg := &config.Config{Shell: "sh", Port: 7999, OwnEnv: true, Servers: []config.Server{{Name: "worker", Cmd: "sleep 30", Dir: state}}}
	sup := openSupervisor(cfg, state)
	defer sup.Shutdown(nil)
	applyConfig(sup, cfg)
	ts := tailnet.Preloaded(&tailnet.Status{})
	s := New(Options{Supervisor: sup, Share: share.New(7999, state, ts), Remote: remote.New(7999, state, ts),
		StateDir: state, Token: signing.RandomHex(32), Port: 7999})
	get := func(host string) (int, string) {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Host = host
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	if code, body := get("worker.localhost:7999"); code != http.StatusNotFound || !strings.Contains(body, "worker has no port") {
		t.Errorf("worker.localhost: %d %q, want 404 saying it has no port", code, body)
	}
	if code, body := get("nobody.localhost:7999"); code != http.StatusNotFound || !strings.Contains(body, "There is no server called nobody.") {
		t.Errorf("nobody.localhost: %d %q, want 404 saying there is no such server", code, body)
	}
}
