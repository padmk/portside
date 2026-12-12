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

	tea "charm.land/bubbletea/v2"

	"github.com/padmk/portside/internal/app"
	"github.com/padmk/portside/internal/client"
	"github.com/padmk/portside/internal/paths"
	procports "github.com/padmk/portside/internal/ports"
	"github.com/padmk/portside/internal/server"
	"github.com/padmk/portside/internal/signing"
	"github.com/padmk/portside/internal/tui/keymap"
	"github.com/padmk/portside/internal/tui/ports"
	"github.com/padmk/portside/internal/tui/ui"
)

// Kill in the Ports pane sends the process the dialog named (pid and start
// time), also when the list refreshed while the dialog was open and the pid
// now belongs to another process: the daemon then finds no such process and
// stops nothing.
func TestKillSendsTheConfirmedProcess(t *testing.T) {
	const token = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	epoch := signing.NewEpoch()
	m := testModel(t)
	stateDir := t.TempDir()
	t.Setenv(app.Env("STATE_DIR"), stateDir)
	if err := os.WriteFile(filepath.Join(paths.StateDir(), paths.TokenName), []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	listeners := []server.ListenerView{{
		Listener: procports.Listener{Port: 3000, PID: 4242, Command: "python3", Start: "Thu Nov 26 10:00:00 2026"},
	}}
	var gotKill *server.KillRequest

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body []byte
		status := http.StatusOK
		switch r.URL.Path {
		case "/api/health":
			body, _ = json.Marshal(server.Health{App: app.ID, Name: app.Name, Version: app.Version, API: server.APIVersion})
		case "/api/listeners":
			mu.Lock()
			body, _ = json.Marshal(map[string]any{"listeners": listeners})
			mu.Unlock()
		case "/api/listeners/kill":
			var req server.KillRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			gotKill = &req
			mu.Unlock()
			body, _ = json.Marshal(server.KillReply{Code: server.KillFree})
		default:
			status = http.StatusNotFound
			body = []byte(`{"error":"not found"}`)
		}
		signing.ProveReply(w.Header(), r.Header, token, epoch, status, body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
	defer ts.Close()

	u, _ := url.Parse(ts.URL)
	port, _ := strconv.Atoi(u.Port())

	m.env.Client = client.New(port)

	// Open ports pane and load initial list: python3 pid 4242 start 10:00:00.
	p := m.paneOf(keymap.ScopePorts).(*ports.Pane)
	m.showPorts = true
	m.syncLeft()
	openMsg := p.Open(&m.env)()
	m.Update(openMsg)

	// User triggers Kill on python3 (pid 4242) -> confirmation dialog opens.
	_, cmd := m.Update(ui.ActMsg{ID: "kill", Item: ui.PortItem(4242, 3000)})
	drive(m, cmd)
	if m.confirm == nil {
		t.Fatalf("expected confirmation dialog (openMsg=%+v, listeners=%+v, notice=%+v)", openMsg, p.Listeners(), m.notice)
	}
	yes := m.confirm.Yes

	// While dialog is open, PID 4242 on port 3000 is replaced by postgres (start 10:05:00),
	// and the ports pane refreshes.
	mu.Lock()
	listeners = []server.ListenerView{{
		Listener: procports.Listener{Port: 3000, PID: 4242, Command: "postgres", Start: "Thu Nov 26 10:05:00 2026"},
	}}
	mu.Unlock()
	m.Update(p.Refresh(&m.env)())

	// User confirms the dialog that still displays "python3 (pid 4242)".
	m.confirm = nil
	_, cmd = m.Update(yes())
	// Run the returned batch (ports.Free + spin) synchronously until gotKill is recorded.
	if batch, ok := cmd().(tea.BatchMsg); ok {
		for _, c := range batch {
			if c != nil {
				c()
			}
		}
	}

	mu.Lock()
	req := gotKill
	mu.Unlock()
	if req == nil {
		t.Fatal("no /api/listeners/kill request sent")
	}
	if req.PID != 4242 || req.Port != 3000 || req.Start != "Thu Nov 26 10:00:00 2026" || req.Force {
		t.Fatalf("the kill request names another process than the dialog: %+v", *req)
	}
}
