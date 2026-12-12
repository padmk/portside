package tui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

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

// Kill in the Ports pane sends the process the dialog named (pid and start
// time), also when the list refreshed while the dialog was open and the pid
// now belongs to another process: the daemon then finds no such process and
// stops nothing.
func TestKillSendsTheConfirmedProcess(t *testing.T) {
	var mu sync.Mutex
	listeners := []server.ListenerView{{
		Listener: procports.Listener{Port: 3000, PID: 4242, Command: "python3", Start: "Thu Nov 26 10:00:00 2026"},
	}}
	var gotKill *server.KillRequest
	m := testModel(t)
	m.env.Client = fakeDaemon(t, func(r *http.Request) (int, any) {
		switch r.URL.Path {
		case "/api/listeners":
			mu.Lock()
			defer mu.Unlock()
			return http.StatusOK, map[string]any{"listeners": listeners}
		case "/api/listeners/kill":
			var req server.KillRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			gotKill = &req
			mu.Unlock()
			return http.StatusOK, server.KillReply{Code: server.KillFree}
		}
		return http.StatusNotFound, map[string]string{"error": "not found"}
	})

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

// fakeDaemon is a client of a daemon that answers health itself and every
// other request with handle's status and JSON body.
func fakeDaemon(t *testing.T, handle func(r *http.Request) (int, any)) *client.Client {
	t.Helper()
	const token = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	epoch := signing.NewEpoch()
	t.Setenv(app.Env("STATE_DIR"), t.TempDir())
	if err := os.WriteFile(filepath.Join(paths.StateDir(), paths.TokenName), []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status, reply := http.StatusOK, any(server.Health{App: app.ID, Name: app.Name, Version: app.Version, API: server.APIVersion})
		if r.URL.Path != "/api/health" {
			status, reply = handle(r)
		}
		body, _ := json.Marshal(reply)
		signing.ProveReply(w.Header(), r.Header, token, epoch, status, body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
	t.Cleanup(ts.Close)
	u, _ := url.Parse(ts.URL)
	port, _ := strconv.Atoi(u.Port())
	return client.New(port)
}

// Free port on a blocked server frees the port and starts nothing: the
// server keeps its ordinary Start. The answer says when the port is free,
// and a holder that outlasts SIGTERM is offered Force kill, which also
// starts nothing.
func TestFreePortOfABlockedServerStartsNothing(t *testing.T) {
	for _, busy := range []bool{false, true} {
		var mu sync.Mutex
		var calls []string
		var kills []server.KillRequest
		m := testModel(t)
		m.env.Client = fakeDaemon(t, func(r *http.Request) (int, any) {
			mu.Lock()
			defer mu.Unlock()
			calls = append(calls, r.URL.Path)
			if r.URL.Path != "/api/listeners/kill" {
				return http.StatusOK, map[string]any{}
			}
			var req server.KillRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			kills = append(kills, req)
			if busy && !req.Force {
				holder := procports.Listener{Port: 3000, PID: 4242, Command: "python3", Start: "S"}
				return http.StatusConflict, server.KillReply{Code: server.KillBusy, Error: "port 3000 is still busy", Holder: &holder}
			}
			return http.StatusOK, server.KillReply{Code: server.KillFree}
		})
		st := *m.env.State
		st.Servers = slices.Clone(st.Servers)
		for i := range st.Servers {
			if st.Servers[i].Name == "blog" {
				st.Servers[i].Status = supervisor.Blocked
				st.Servers[i].External = &procports.Listener{Port: 3000, PID: 4242, Command: "python3", Start: "S"}
			}
		}
		m.Update(ui.StateMsg{State: &st})

		_, cmd := m.Update(ui.ActMsg{ID: "free-port", Item: ui.ServerItem("blog")})
		drive(m, cmd)
		if m.confirm == nil || m.confirm.Confirm != "Free port" {
			t.Fatalf("busy %v: free-port asks %+v", busy, m.confirm)
		}
		confirm := func() {
			yes := m.confirm.Yes
			m.confirm = nil
			msg := yes()
			// The request runs to its end, and its answer goes to the model.
			_, cmd := m.Update(msg)
			if done, ok := runUntil[ports.FreeDoneMsg](cmd); ok {
				_, after := m.Update(done)
				drive(m, after)
			}
		}
		confirm()
		if busy {
			if m.confirm == nil || m.confirm.Confirm != "Force kill" {
				t.Fatalf("a holder that outlasts SIGTERM: dialog %+v", m.confirm)
			}
			confirm()
		}
		mu.Lock()
		got, sent := slices.Clone(calls), slices.Clone(kills)
		mu.Unlock()
		want := []string{"/api/listeners/kill"}
		if busy {
			want = append(want, "/api/listeners/kill")
		}
		if !slices.Equal(got, want) {
			t.Fatalf("busy %v: requests %v, want only the kill action, no Start", busy, got)
		}
		if last := sent[len(sent)-1]; last.Force != busy || last.PID != 4242 || last.Start != "S" {
			t.Fatalf("busy %v: kill requests %+v", busy, sent)
		}
		if m.notice == nil || m.notice.Text != "port 3000 is free" {
			t.Errorf("busy %v: notice %+v, want that the port is free", busy, m.notice)
		}
	}
}

// runUntil runs cmd and the commands of the batches it returns until one
// returns a message of type M (also inside the session's ui.GenMsg).
func runUntil[M any](cmd tea.Cmd) (M, bool) {
	var zero M
	if cmd == nil {
		return zero, false
	}
	done := make(chan tea.Msg, 1)
	go func() { done <- cmd() }()
	var msg tea.Msg
	select {
	case msg = <-done:
	case <-time.After(2 * time.Second):
		return zero, false
	}
	if g, ok := msg.(ui.GenMsg); ok {
		msg = g.Msg
	}
	if m, ok := msg.(M); ok {
		return m, true
	}
	if batch, ok := msg.(tea.BatchMsg); ok {
		for _, c := range batch {
			if m, ok := runUntil[M](c); ok {
				return m, true
			}
		}
	}
	return zero, false
}
