package cli

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/padmk/portside/internal/paths"
	"github.com/padmk/portside/internal/signing"
)

func TestRefusedRemoveLeavesTheServerRunning(t *testing.T) {
	cfg, state, _ := isolateDaemon(t)
	const config = "[servers.db]\ncmd = 'x'\n[servers.web]\ncmd = 'y'\ndepends_on = ['db']\n"
	if err := os.WriteFile(cfg, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	d := &handoffDaemon{token: signing.RandomHex(32)}
	if err := os.WriteFile(filepath.Join(state, paths.TokenName), []byte(d.token), 0o600); err != nil {
		t.Fatal(err)
	}
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet {
			t.Errorf("refused rm sent %s %s", r.Method, r.URL.Path)
		}
		w := httptest.NewRecorder()
		d.ServeHTTP(w, r)
		return w.Result(), nil
	})
	if code := Main([]string{"rm", "db"}); code != 1 {
		t.Errorf("removing a dependency exited %d, want 1", code)
	}
	if data, err := os.ReadFile(cfg); err != nil || string(data) != config {
		t.Fatalf("config after refused rm: %q, err %v", data, err)
	}
}
