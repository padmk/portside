package tui

import (
	"net/http"
	"sync"
	"testing"

	"github.com/padmk/portside/internal/api"
	procports "github.com/padmk/portside/internal/ports"
	"github.com/padmk/portside/internal/tui/keymap"
	"github.com/padmk/portside/internal/tui/ports"
	"github.com/padmk/portside/internal/tui/tuitest"
	"github.com/padmk/portside/internal/tui/ui"
)

// Confirming kill on a managed server's port acts on the run the dialog
// named: when that server has since restarted on another port with
// another process, its new run is not stopped.
func TestKillOnManagedPortDoesNotStopTheReplacementRun(t *testing.T) {
	m := testModel(t)
	var mu sync.Mutex
	listeners := []api.ListenerView{{
		Listener: procports.Listener{Port: 3000, PID: 4242, Command: "node", Start: "Thu Nov 26 10:00:00 2026"},
		Managed:  true, Server: "web",
	}}
	m.env.Client = tuitest.Daemon(t, func(r *http.Request) (int, any) {
		if r.URL.Path != "/api/listeners" {
			return http.StatusNotFound, map[string]string{"error": "not found"}
		}
		mu.Lock()
		defer mu.Unlock()
		return http.StatusOK, map[string]any{"listeners": []api.ListenerView{listeners[0]}}
	}, nil)

	m.env.State = &api.State{Servers: []api.View{{Name: "web", PID: 4242, Port: 3000, Status: api.Running, CanStop: true, CanRestart: true}}}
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
