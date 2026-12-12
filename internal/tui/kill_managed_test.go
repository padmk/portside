package tui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	"github.com/padmk/portside/internal/app"
	"github.com/padmk/portside/internal/client"
	"github.com/padmk/portside/internal/paths"
	procports "github.com/padmk/portside/internal/ports"
	"github.com/padmk/portside/internal/server"
	"github.com/padmk/portside/internal/signing"
	"github.com/padmk/portside/internal/supervisor"
	"github.com/padmk/portside/internal/tui/keymap"
	"github.com/padmk/portside/internal/tui/ports"
	"github.com/padmk/portside/internal/tui/ui"
)

// Confirming kill on a managed server's port acts on the run the dialog
// named: when that server has since restarted on another port with
// another process, its new run is not stopped.
func TestKillOnManagedPortDoesNotStopTheReplacementRun(t *testing.T) {
	m := testModel(t)
	dir := t.TempDir()
	t.Setenv(app.Env("STATE_DIR"), dir)
	token, epoch := signing.RandomHex(32), signing.NewEpoch()
	if err := os.WriteFile(filepath.Join(dir, paths.TokenName), []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	listeners := []server.ListenerView{{
		Listener: procports.Listener{Port: 3000, PID: 4242, Command: "node", Start: "Thu Nov 26 10:00:00 2026"},
		Managed:  true, Server: "web",
	}}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body []byte
		switch r.URL.Path {
		case "/api/health":
			body, _ = json.Marshal(server.Health{App: app.ID, Name: app.Name, Version: app.Version, API: server.APIVersion})
		case "/api/listeners":
			mu.Lock()
			body, _ = json.Marshal(map[string]any{"listeners": listeners})
			mu.Unlock()
		default:
			body = []byte(`{"error":"not found"}`)
			signing.ProveReply(w.Header(), r.Header, token, epoch, http.StatusNotFound, body)
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write(body)
			return
		}
		signing.ProveReply(w.Header(), r.Header, token, epoch, http.StatusOK, body)
		_, _ = w.Write(body)
	}))
	defer ts.Close()
	u, _ := url.Parse(ts.URL)
	port, _ := strconv.Atoi(u.Port())
	m.env.Client = client.New(port)

	m.env.State = &server.State{Servers: []supervisor.View{{Name: "web", PID: 4242, Port: 3000, Status: supervisor.Running}}}
	pane := m.paneOf(keymap.ScopePorts).(*ports.Pane)
	m.showPorts = true
	m.syncLeft()
	m.Update(pane.Open(&m.env)())
	_, cmd := m.Update(ui.ActMsg{ID: "kill", Item: ui.PortItem(4242, 3000)})
	drive(m, cmd)
	if m.confirm == nil {
		t.Fatal("expected a confirmation for web on port 3000")
	}
	yes := m.confirm.Yes

	// web restarts on port 3001 with another process while the dialog is open.
	mu.Lock()
	listeners[0].PID, listeners[0].Port = 4243, 3001
	mu.Unlock()
	m.env.State.Servers[0].PID, m.env.State.Servers[0].Port = 4243, 3001
	m.Update(pane.Refresh(&m.env)())
	m.confirm = nil
	msg := yes()
	if free, ok := msg.(ports.FreeMsg); !ok || free.Holder.PID != 4242 || free.Holder.Port != 3000 {
		t.Fatalf("the confirmation runs %+v, want freeing port 3000 from pid 4242", msg)
	}
	m.Update(msg)
	if _, queued := m.inProgress("stop", ui.ServerItem("web")); queued {
		t.Fatal("confirming the vanished port queued a Stop for the replacement run on port 3001")
	}
}
