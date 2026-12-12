package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/ports"
	"github.com/padmk/portside/internal/supervisor"
)

// fakeHolder is a foreign process on a port as a kill action's fake system
// shows it: the signals it got, and hooks a test uses to order events.
type fakeHolder struct {
	mu      sync.Mutex
	pid     int
	start   string
	signals []syscall.Signal
	free    bool // the port is free
	// gone frees the port on SIGTERM (or SIGKILL with killOnly).
	gone, killOnly bool
	// beforeSignal runs after the identity check, right before the signal
	// step (the second holder lookup).
	beforeSignal func()
	// signalled is closed after the first signal.
	signalled chan struct{}
	lookups   int
}

func (h *fakeHolder) Signal(sig syscall.Signal) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.signals = append(h.signals, sig)
	if h.gone && (!h.killOnly || sig == syscall.SIGKILL) {
		h.free = true
	}
	if len(h.signals) == 1 && h.signalled != nil {
		close(h.signalled)
	}
	return nil
}

func (h *fakeHolder) Close() {}

func (h *fakeHolder) sent() []syscall.Signal {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.signals)
}

func (h *fakeHolder) setFree() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.free = true
}

// system is a kill system in which h holds port, with real process
// identities left out.
func (h *fakeHolder) system(port int) killSystem {
	return killSystem{
		holder: func(_ context.Context, p, pid int) (ports.Listener, bool) {
			h.mu.Lock()
			h.lookups++
			before := h.beforeSignal
			second := h.lookups == 2
			ok := p == port && pid == h.pid && !h.free
			h.mu.Unlock()
			if second && before != nil {
				before()
			}
			return ports.Listener{Port: p, PID: pid, Command: "holder"}, ok
		},
		owner: func(_ context.Context, p int) (ports.Listener, bool) {
			h.mu.Lock()
			defer h.mu.Unlock()
			return ports.Listener{Port: p, PID: h.pid, Command: "holder"}, p == port && !h.free
		},
		open: func(pid int, start string) (signaller, bool) {
			return h, pid == h.pid && start == h.start
		},
		listening: func(int) bool {
			h.mu.Lock()
			defer h.mu.Unlock()
			return !h.free
		},
		start: func(int) string { return h.start },
		grace: 300 * time.Millisecond,
		poll:  10 * time.Millisecond,
	}
}

// freePort returns a port nothing listens on now.
func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

// killConfig has the server web on port, not running.
func killConfig(t *testing.T, port int) *config.Config {
	return &config.Config{Shell: "sh", Port: 7999, Servers: []config.Server{{
		Name: "web", Dir: t.TempDir(), Enabled: true, Restart: config.RestartNo, Stop: time.Second, Port: port, Cmd: "sleep 60",
	}}}
}

// fakePID is a pid no process here has.
const fakePID = 1 << 22

func killRequest(port int, start string, force bool, thenStart string) string {
	b, _ := json.Marshal(KillRequest{Port: port, PID: fakePID, Start: start, Force: force, ThenStart: thenStart})
	return string(b)
}

func decodeKill(t *testing.T, out []byte) KillReply {
	t.Helper()
	var r KillReply
	if err := json.Unmarshal(out, &r); err != nil {
		t.Fatalf("reply %s: %v", out, err)
	}
	return r
}

// A Stop of the server on the port, given after the identity check and
// before the signal, cancels the kill: nothing is signalled and the server
// to start afterwards stays stopped.
func TestKillCancelledByStopBeforeSignal(t *testing.T) {
	port := freePort(t)
	s, sup, call := newAPIServer(t, killConfig(t, port), nil)
	h := &fakeHolder{pid: fakePID, start: "S", gone: true}
	h.beforeSignal = func() {
		if code, out := call(http.MethodPost, "/api/servers/web/stop", "{}"); code != http.StatusOK {
			t.Errorf("stop: %d %s", code, out)
		}
	}
	s.killSys = h.system(port)
	code, out := call(http.MethodPost, "/api/listeners/kill", killRequest(port, "S", false, "web"))
	if r := decodeKill(t, out); code != http.StatusConflict || r.Code != KillCancelled {
		t.Fatalf("kill: %d %s", code, out)
	}
	if got := h.sent(); len(got) != 0 {
		t.Fatalf("signals after a stop: %v", got)
	}
	if v := viewNamed(t, sup, "web"); v.Status != supervisor.Stopped || v.Wanted {
		t.Fatalf("web after the cancelled kill: %s, wanted %v", v.Status, v.Wanted)
	}
}

// A Stop of the server to start, given after the signal while the action
// waits for the port, cancels the start that would follow: the Stop is not
// undone.
func TestStopAfterSignalPreventsThenStart(t *testing.T) {
	port := freePort(t)
	s, sup, call := newAPIServer(t, killConfig(t, port), nil)
	h := &fakeHolder{pid: fakePID, start: "S", signalled: make(chan struct{})}
	s.killSys = h.system(port)
	s.killSys.grace = 5 * time.Second
	done := make(chan []byte, 1)
	go func() {
		_, out := call(http.MethodPost, "/api/listeners/kill", killRequest(port, "S", false, "web"))
		done <- out
	}()
	select {
	case <-h.signalled:
	case <-time.After(5 * time.Second):
		t.Fatal("no signal")
	}
	if code, out := call(http.MethodPost, "/api/servers/web/stop", "{}"); code != http.StatusOK {
		t.Fatalf("stop: %d %s", code, out)
	}
	h.setFree()
	if r := decodeKill(t, <-done); r.Code != KillCancelled {
		t.Fatalf("kill after the stop: %+v", r)
	}
	time.Sleep(100 * time.Millisecond)
	if v := viewNamed(t, sup, "web"); v.Status != supervisor.Stopped || v.Wanted {
		t.Fatalf("web after the stop: %s, wanted %v", v.Status, v.Wanted)
	}
}

// Without a Stop, the port freed by SIGTERM is followed by the start.
func TestKillThenStart(t *testing.T) {
	port := freePort(t)
	s, sup, call := newAPIServer(t, killConfig(t, port), nil)
	h := &fakeHolder{pid: fakePID, start: "S", gone: true}
	s.killSys = h.system(port)
	code, out := call(http.MethodPost, "/api/listeners/kill", killRequest(port, "S", false, "web"))
	if r := decodeKill(t, out); code != http.StatusOK || r.Code != KillFree || r.Server == nil {
		t.Fatalf("kill: %d %s", code, out)
	}
	if got := h.sent(); !slices.Equal(got, []syscall.Signal{syscall.SIGTERM}) {
		t.Fatalf("signals: %v", got)
	}
	waitView(t, sup, "web", "running", func(v supervisor.View) bool { return v.PID != 0 })
}

// The action never escalates on its own: a holder that outlasts SIGTERM is
// reported busy with its holder, and only a request with force sends
// SIGKILL.
func TestKillDoesNotEscalateByItself(t *testing.T) {
	port := freePort(t)
	s, _, call := newAPIServer(t, killConfig(t, port), nil)
	h := &fakeHolder{pid: fakePID, start: "S", gone: true, killOnly: true}
	s.killSys = h.system(port)
	code, out := call(http.MethodPost, "/api/listeners/kill", killRequest(port, "S", false, ""))
	r := decodeKill(t, out)
	if code != http.StatusConflict || r.Code != KillBusy || r.Holder == nil || r.Holder.PID != fakePID {
		t.Fatalf("kill of a holder that ignores SIGTERM: %d %s", code, out)
	}
	if got := h.sent(); !slices.Equal(got, []syscall.Signal{syscall.SIGTERM}) {
		t.Fatalf("signals without force: %v", got)
	}
	code, out = call(http.MethodPost, "/api/listeners/kill", killRequest(port, "S", true, ""))
	if r := decodeKill(t, out); code != http.StatusOK || r.Code != KillFree {
		t.Fatalf("force kill: %d %s", code, out)
	}
	if got := h.sent(); !slices.Equal(got, []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL}) {
		t.Fatalf("signals with force: %v", got)
	}
}

// A different pid on the port, or the pid with another start time (a
// process that took the pid over), gets no signal. The second case holds a
// real process this test started, through the daemon's own identification.
func TestKillChecksTheIdentity(t *testing.T) {
	port := freePort(t)
	s, _, call := newAPIServer(t, killConfig(t, port), nil)
	h := &fakeHolder{pid: fakePID + 1, start: "S", gone: true}
	s.killSys = h.system(port)
	code, out := call(http.MethodPost, "/api/listeners/kill", killRequest(port, "S", false, ""))
	if r := decodeKill(t, out); code != http.StatusConflict || r.Code != KillChanged {
		t.Fatalf("kill of another pid: %d %s", code, out)
	}
	if got := h.sent(); len(got) != 0 {
		t.Fatalf("another pid got %v", got)
	}

	child := exec.Command("sleep", "30")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	// The wait's error only says how the child ended, which the select
	// below reads from the channel's closing.
	exited := make(chan struct{})
	go func() { _ = child.Wait(); close(exited) }()
	t.Cleanup(func() { _ = child.Process.Kill(); <-exited })
	pid := child.Process.Pid
	start := supervisor.ProcessStart(pid)
	if start == "" {
		t.Fatal("no start time for a running process")
	}
	real := hostKillSystem()
	s.killSys = h.system(port)
	s.killSys.holder = func(_ context.Context, p, q int) (ports.Listener, bool) {
		return ports.Listener{Port: p, PID: q, Command: "sleep"}, p == port && q == pid
	}
	s.killSys.open = real.open
	body := fmt.Sprintf(`{"port":%d,"pid":%d,"start":%q}`, port, pid, "Thu Jan 1 00:00:00 1970")
	code, out = call(http.MethodPost, "/api/listeners/kill", body)
	if r := decodeKill(t, out); code != http.StatusConflict || r.Code != KillChanged {
		t.Fatalf("kill with another start time: %d %s", code, out)
	}
	select {
	case <-exited:
		t.Fatal("the process with another start time was signalled")
	case <-time.After(200 * time.Millisecond):
	}
}

// A holder that is a server this daemon runs is stopped like a Stop, not
// signalled.
func TestKillOfManagedHolderStopsIt(t *testing.T) {
	port := freePort(t)
	s, sup, call := newAPIServer(t, killConfig(t, port), nil)
	if err := sup.Start("web", supervisor.StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitView(t, sup, "web", "running", func(v supervisor.View) bool { return v.PID != 0 })
	pid := viewNamed(t, sup, "web").PID
	start := supervisor.ProcessStart(pid)
	h := &fakeHolder{pid: pid, start: start}
	s.killSys = h.system(port)
	s.killSys.open = func(int, string) (signaller, bool) {
		t.Error("a managed holder was opened for a signal")
		return nil, false
	}
	s.killSys.listening = func(int) bool { return viewNamed(t, sup, "web").PID != 0 }
	s.killSys.owner = func(_ context.Context, p int) (ports.Listener, bool) {
		return ports.Listener{Port: p, PID: pid, Command: "sh"}, viewNamed(t, sup, "web").PID != 0
	}
	body := fmt.Sprintf(`{"port":%d,"pid":%d,"start":%q}`, port, pid, start)
	code, out := call(http.MethodPost, "/api/listeners/kill", body)
	if r := decodeKill(t, out); code != http.StatusOK || r.Code != KillFree {
		t.Fatalf("kill of a managed holder: %d %s", code, out)
	}
	if v := viewNamed(t, sup, "web"); v.Status != supervisor.Stopped || v.Wanted {
		t.Fatalf("the managed holder after the kill: %s, wanted %v", v.Status, v.Wanted)
	}
}

// An upgrade in place waits for a kill action under way: it is refused
// with the reason, and the upgrade is not attempted.
func TestUpgradeDeferredWhileKillActive(t *testing.T) {
	port := freePort(t)
	upgrades := 0
	s, _, call := newAPIServer(t, killConfig(t, port), func(o *Options) {
		o.Upgrade = func(string) error { upgrades++; return errors.New("not in a test") }
	})
	h := &fakeHolder{pid: fakePID, start: "S", signalled: make(chan struct{})}
	s.killSys = h.system(port)
	s.killSys.grace = 5 * time.Second
	done := make(chan KillReply, 1)
	go func() {
		_, out := call(http.MethodPost, "/api/listeners/kill", killRequest(port, "S", false, ""))
		done <- decodeKill(t, out)
	}()
	<-h.signalled
	code, out := call(http.MethodPost, "/api/upgrade", "{}")
	if code != http.StatusConflict || !strings.Contains(string(out), "being freed") || upgrades != 0 {
		t.Fatalf("upgrade during a kill: %d %s, %d attempts", code, out, upgrades)
	}
	h.setFree()
	if r := <-done; r.Code != KillFree {
		t.Fatalf("kill: %+v", r)
	}
	if code, _ := call(http.MethodPost, "/api/upgrade", "{}"); code != http.StatusConflict || upgrades != 1 {
		t.Fatalf("upgrade after the kill: %d, %d attempts", code, upgrades)
	}
}

// The daemon's shutdown cancels a kill action before its signal.
func TestShutdownCancelsKill(t *testing.T) {
	port := freePort(t)
	s, _, call := newAPIServer(t, killConfig(t, port), nil)
	h := &fakeHolder{pid: fakePID, start: "S", gone: true}
	h.beforeSignal = s.EndKills
	s.killSys = h.system(port)
	code, out := call(http.MethodPost, "/api/listeners/kill", killRequest(port, "S", false, ""))
	if r := decodeKill(t, out); code != http.StatusConflict || r.Code != KillCancelled {
		t.Fatalf("kill during the shutdown: %d %s", code, out)
	}
	if got := h.sent(); len(got) != 0 {
		t.Fatalf("signals during the shutdown: %v", got)
	}
}

// POST /api/shutdown cancels a kill action before it answers: a kill whose
// signal step comes after the accepted shutdown sends nothing.
func TestShutdownRouteCancelsKillBeforeReplying(t *testing.T) {
	port := freePort(t)
	s, _, call := newAPIServer(t, killConfig(t, port), func(o *Options) { o.Shutdown = func(bool) {} })
	h := &fakeHolder{pid: fakePID, start: "S", gone: true}
	h.beforeSignal = func() {
		if code, out := call(http.MethodPost, "/api/shutdown", "{}"); code != http.StatusOK {
			t.Errorf("shutdown: %d %s", code, out)
		}
	}
	s.killSys = h.system(port)
	code, out := call(http.MethodPost, "/api/listeners/kill", killRequest(port, "S", false, ""))
	if r := decodeKill(t, out); code != http.StatusConflict || r.Code != KillCancelled {
		t.Fatalf("kill after the shutdown was accepted: %d %s", code, out)
	}
	if got := h.sent(); len(got) != 0 {
		t.Fatalf("signals after the shutdown was accepted: %v", got)
	}
	if code, out := call(http.MethodPost, "/api/listeners/kill", killRequest(port, "S", false, "")); code != http.StatusConflict || !strings.Contains(string(out), "shutting down") {
		t.Fatalf("a kill after the shutdown: %d %s", code, out)
	}
}

// A group Stop cancels the kill actions of every member, also a blocked
// one the Stop has nothing else to do for: its thenStart does not run.
func TestGroupStopCancelsKillOfBlockedMember(t *testing.T) {
	portWeb, portAPI := freePort(t), freePort(t)
	cfg := &config.Config{Shell: "sh", Port: 7999, Servers: []config.Server{
		{Name: "web", Group: "app", Dir: t.TempDir(), Enabled: true, Restart: config.RestartNo, Stop: time.Second, Port: portWeb, Cmd: "sleep 60"},
		{Name: "api", Group: "app", Dir: t.TempDir(), Enabled: true, Restart: config.RestartNo, Stop: time.Second, Port: portAPI, Cmd: "sleep 60"},
	}}
	s, sup, call := newAPIServer(t, cfg, nil)
	if err := sup.Start("api", supervisor.StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitView(t, sup, "api", "running", func(v supervisor.View) bool { return v.PID != 0 })
	h := &fakeHolder{pid: fakePID, start: "S", signalled: make(chan struct{})}
	s.killSys = h.system(portWeb)
	s.killSys.grace = 5 * time.Second
	done := make(chan KillReply, 1)
	go func() {
		_, out := call(http.MethodPost, "/api/listeners/kill", killRequest(portWeb, "S", false, "web"))
		done <- decodeKill(t, out)
	}()
	<-h.signalled
	if code, out := call(http.MethodPost, "/api/bulk", `{"action":"stop","groups":["app"]}`); code != http.StatusOK {
		t.Fatalf("group stop: %d %s", code, out)
	}
	h.setFree()
	if r := <-done; r.Code != KillCancelled {
		t.Fatalf("kill after the group stop: %+v", r)
	}
	time.Sleep(100 * time.Millisecond)
	if v := viewNamed(t, sup, "web"); v.Status != supervisor.Stopped || v.Wanted {
		t.Fatalf("web after the group stop: %s, wanted %v", v.Status, v.Wanted)
	}
}

// A client Stop of the managed holder the action is stopping cancels the
// action: the server to start afterwards stays stopped.
func TestClientStopOfManagedHolderCancelsThenStart(t *testing.T) {
	port := freePort(t)
	cfg := &config.Config{Shell: "sh", Port: 7999, Servers: []config.Server{
		{Name: "api", Dir: t.TempDir(), Enabled: true, Restart: config.RestartNo, Stop: 2 * time.Second, Port: port, Cmd: "trap '' INT TERM; sleep 60"},
		{Name: "web", Dir: t.TempDir(), Enabled: true, Restart: config.RestartNo, Stop: time.Second, Port: port, Cmd: "sleep 60"},
	}}
	s, sup, call := newAPIServer(t, cfg, nil)
	if err := sup.Start("api", supervisor.StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitView(t, sup, "api", "running", func(v supervisor.View) bool { return v.PID != 0 })
	pid := viewNamed(t, sup, "api").PID
	start := supervisor.ProcessStart(pid)
	h := &fakeHolder{pid: pid, start: start}
	s.killSys = h.system(port)
	s.killSys.listening = func(int) bool { return viewNamed(t, sup, "api").PID != 0 }
	s.killSys.owner = func(_ context.Context, p int) (ports.Listener, bool) {
		return ports.Listener{Port: p, PID: pid, Command: "sh"}, viewNamed(t, sup, "api").PID != 0
	}
	done := make(chan KillReply, 1)
	go func() {
		body := fmt.Sprintf(`{"port":%d,"pid":%d,"start":%q,"thenStart":"web"}`, port, pid, start)
		_, out := call(http.MethodPost, "/api/listeners/kill", body)
		done <- decodeKill(t, out)
	}()
	waitView(t, sup, "api", "stopping", func(v supervisor.View) bool { return v.Status == supervisor.Stopping })
	if code, out := call(http.MethodPost, "/api/servers/api/stop", "{}"); code != http.StatusOK {
		t.Fatalf("stop api: %d %s", code, out)
	}
	if r := <-done; r.Code != KillCancelled {
		t.Fatalf("kill after the client stop of its holder: %+v", r)
	}
	time.Sleep(100 * time.Millisecond)
	if v := viewNamed(t, sup, "web"); v.Status != supervisor.Stopped || v.Wanted {
		t.Fatalf("web after the stop: %s, wanted %v", v.Status, v.Wanted)
	}
}

// The managed holder is stopped only while its process is still the one
// the client saw, checked right before the Stop: one whose start time
// changed since the request came in is left running.
func TestManagedHolderIdentityCheckedBeforeStop(t *testing.T) {
	port := freePort(t)
	s, sup, call := newAPIServer(t, killConfig(t, port), nil)
	if err := sup.Start("web", supervisor.StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitView(t, sup, "web", "running", func(v supervisor.View) bool { return v.PID != 0 })
	pid := viewNamed(t, sup, "web").PID
	start := supervisor.ProcessStart(pid)
	h := &fakeHolder{pid: pid, start: start}
	s.killSys = h.system(port)
	// The pid passes to another process right after the holder lookup.
	s.killSys.holder = func(_ context.Context, p, q int) (ports.Listener, bool) {
		h.mu.Lock()
		h.start = "recycled"
		h.mu.Unlock()
		return ports.Listener{Port: p, PID: q, Command: "sh"}, p == port && q == pid
	}
	s.killSys.start = func(int) string {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.start
	}
	body := fmt.Sprintf(`{"port":%d,"pid":%d,"start":%q}`, port, pid, start)
	code, out := call(http.MethodPost, "/api/listeners/kill", body)
	if r := decodeKill(t, out); code != http.StatusConflict || r.Code != KillChanged {
		t.Fatalf("kill of a recycled managed pid: %d %s", code, out)
	}
	if v := viewNamed(t, sup, "web"); v.PID != pid {
		t.Fatalf("the managed server was stopped: %+v", v)
	}
}

// The wait for the port asks the socket table that found the holder: a
// holder that ignores SIGTERM on an address the loopback probe does not
// reach is reported busy, not free.
func TestKillWaitSeesAHolderOffLoopback(t *testing.T) {
	port := freePort(t)
	s, _, call := newAPIServer(t, killConfig(t, port), nil)
	h := &fakeHolder{pid: fakePID, start: "S"}
	s.killSys = h.system(port)
	s.killSys.listening = func(int) bool { return false } // nothing on loopback
	code, out := call(http.MethodPost, "/api/listeners/kill", killRequest(port, "S", false, ""))
	if r := decodeKill(t, out); code != http.StatusConflict || r.Code != KillBusy || r.Holder == nil || r.Holder.PID != fakePID {
		t.Fatalf("kill of an off-loopback holder that ignores SIGTERM: %d %s", code, out)
	}
}

// Removing the server to start from the config (DELETE, as any config
// apply that drops it) cancels the action before its signal.
func TestDeleteServerCancelsKill(t *testing.T) {
	port := freePort(t)
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "portside.toml")
	text := fmt.Sprintf("port = 7999\n\n[servers.web]\ncmd = \"sleep 60\"\ndir = %q\nport = %d\n", dir, port)
	if err := os.WriteFile(cfgPath, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	s, _, call := newAPIServer(t, cfg, func(o *Options) { o.ConfigPath = cfgPath })
	h := &fakeHolder{pid: fakePID, start: "S", gone: true}
	h.beforeSignal = func() {
		if code, out := call(http.MethodDelete, "/api/servers/web", ""); code != http.StatusOK {
			t.Errorf("delete web: %d %s", code, out)
		}
	}
	s.killSys = h.system(port)
	code, out := call(http.MethodPost, "/api/listeners/kill", killRequest(port, "S", false, "web"))
	if r := decodeKill(t, out); code != http.StatusConflict || r.Code != KillCancelled {
		t.Fatalf("kill after web was removed: %d %s", code, out)
	}
	if got := h.sent(); len(got) != 0 {
		t.Fatalf("signals after web was removed: %v", got)
	}
}

// A Stop of a server still running on its old port after a config change
// cancels a kill action on that port, the one its process holds: the
// server to start afterwards stays stopped.
func TestStopCancelsKillOnTheLivePortOfAStaleServer(t *testing.T) {
	oldPort, newPort := freePort(t), freePort(t)
	dir := t.TempDir()
	server := func(port int) config.Server {
		return config.Server{Name: "api", Dir: dir, Enabled: true, Restart: config.RestartNo, Stop: time.Second, Port: port, Cmd: "sleep 60"}
	}
	web := config.Server{Name: "web", Dir: t.TempDir(), Enabled: true, Restart: config.RestartNo, Stop: time.Second, Port: freePort(t), Cmd: "sleep 60"}
	cfg := &config.Config{Shell: "sh", Port: 7999, Servers: []config.Server{server(oldPort), web}}
	s, sup, call := newAPIServer(t, cfg, nil)
	if err := sup.Start("api", supervisor.StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitView(t, sup, "api", "started", func(v supervisor.View) bool { return v.PID != 0 })
	sup.Apply(&config.Config{Shell: "sh", Port: 7999, Servers: []config.Server{server(newPort), web}})
	if v := viewNamed(t, sup, "api"); !v.Stale || v.Port != oldPort {
		t.Fatalf("api after the port change: stale %v, port %d", v.Stale, v.Port)
	}
	// A foreign process holds the old port and ignores SIGTERM, so the
	// action waits for the port.
	h := &fakeHolder{pid: fakePID, start: "S", signalled: make(chan struct{})}
	s.killSys = h.system(oldPort)
	s.killSys.grace = 5 * time.Second
	done := make(chan KillReply, 1)
	go func() {
		_, out := call(http.MethodPost, "/api/listeners/kill", killRequest(oldPort, "S", false, "web"))
		done <- decodeKill(t, out)
	}()
	<-h.signalled
	if code, out := call(http.MethodPost, "/api/servers/api/stop", "{}"); code != http.StatusOK {
		t.Fatalf("stop api: %d %s", code, out)
	}
	select {
	case r := <-done:
		if r.Code != KillCancelled {
			t.Fatalf("kill on the stale server's port after its stop: %+v", r)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the stop did not cancel the kill on the port its process holds")
	}
	if v := viewNamed(t, sup, "web"); v.Wanted {
		t.Fatalf("web after the stop: %s, wanted", v.Status)
	}
}

// Reading a managed holder's start time runs no subprocess under the lock
// that every Stop, the shutdown and an upgrade take: an upgrade asked for
// meanwhile is answered at once.
func TestManagedHolderIdentityReadOutsideTheKillLock(t *testing.T) {
	port := freePort(t)
	s, sup, call := newAPIServer(t, killConfig(t, port), nil)
	if err := sup.Start("web", supervisor.StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitView(t, sup, "web", "started", func(v supervisor.View) bool { return v.PID != 0 })
	pid := viewNamed(t, sup, "web").PID
	reading, release := make(chan struct{}), make(chan struct{})
	h := &fakeHolder{pid: pid, start: "S"}
	s.killSys = h.system(port)
	s.killSys.start = func(int) string {
		close(reading)
		<-release
		return "changed"
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		call(http.MethodPost, "/api/listeners/kill", fmt.Sprintf(`{"port":%d,"pid":%d,"start":"S"}`, port, pid))
	}()
	<-reading
	answered := make(chan error, 1)
	go func() {
		_, err := s.kills.holdForUpgrade()
		answered <- err
	}()
	select {
	case err := <-answered:
		if err == nil {
			t.Fatal("an upgrade was allowed while a kill action runs")
		}
	case <-time.After(time.Second):
		t.Fatal("the upgrade waited for the start-time read of a kill action")
	}
	close(release)
	<-done
}

// A managed holder is stopped only in the run whose process the action
// checked: a run of the server that started after the check is left
// running, and the action reports that the holder changed.
func TestManagedHolderStopLeavesARunStartedSince(t *testing.T) {
	cfg := killConfig(t, 0)
	cfg.Servers[0].Cmd = "exec sleep 60"
	s, sup, call := newAPIServer(t, cfg, nil)
	if err := sup.Start("web", supervisor.StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitView(t, sup, "web", "started", func(v supervisor.View) bool { return v.PID != 0 })
	old := viewNamed(t, sup, "web").PID
	port := freePort(t)
	h := &fakeHolder{pid: old, start: "S"}
	s.killSys = h.system(port)
	replacement := 0
	s.killSys.start = func(pid int) string {
		if pid == old && replacement == 0 {
			// The checked run is replaced right after its identity is read.
			if err := sup.Restart("web", supervisor.StartOptions{}); err != nil {
				t.Error(err)
			}
			replacement = viewNamed(t, sup, "web").PID
		}
		return "S"
	}
	code, out := call(http.MethodPost, "/api/listeners/kill", fmt.Sprintf(`{"port":%d,"pid":%d,"start":"S"}`, port, old))
	if r := decodeKill(t, out); code != http.StatusConflict || r.Code != KillChanged {
		t.Fatalf("kill of a managed holder replaced after its check: %d %s", code, out)
	}
	if v := viewNamed(t, sup, "web"); replacement == 0 || replacement == old || v.PID != replacement {
		t.Fatalf("web after the kill: pid %d (%s), the run started since was %d", v.PID, v.Status, replacement)
	}
}

// The wait for the port keeps to its grace period also when a lookup of
// the holder is slow: the lookup is cut short at the deadline and the
// holder it found before is reported.
func TestKillWaitKeepsToItsGraceWithASlowLookup(t *testing.T) {
	port := freePort(t)
	s, _, call := newAPIServer(t, killConfig(t, port), nil)
	h := &fakeHolder{pid: fakePID, start: "S"}
	s.killSys = h.system(port)
	s.killSys.grace = 50 * time.Millisecond
	s.killSys.owner = func(ctx context.Context, p int) (ports.Listener, bool) {
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
		return ports.Listener{Port: p, PID: fakePID, Command: "holder"}, true
	}
	at := time.Now()
	code, out := call(http.MethodPost, "/api/listeners/kill", killRequest(port, "S", false, ""))
	if elapsed := time.Since(at); elapsed > 500*time.Millisecond {
		t.Fatalf("the kill waited %s with a grace period of %s: %d %s", elapsed, s.killSys.grace, code, out)
	}
	if r := decodeKill(t, out); r.Code != KillBusy {
		t.Fatalf("kill with a holder that stays: %d %s", code, out)
	}
}

// A kill action cancelled while the wait for the port looks the holder up
// answers cancelled, even when the port still answers a probe after it.
func TestKillCancelledDuringTheHolderLookupIsCancelled(t *testing.T) {
	port := freePort(t)
	s, _, call := newAPIServer(t, killConfig(t, port), nil)
	h := &fakeHolder{pid: fakePID, start: "S"}
	s.killSys = h.system(port)
	s.killSys.grace = 50 * time.Millisecond
	inLookup := make(chan struct{})
	var once sync.Once
	s.killSys.owner = func(ctx context.Context, _ int) (ports.Listener, bool) {
		once.Do(func() { close(inLookup) })
		<-ctx.Done()
		return ports.Listener{}, false
	}
	s.killSys.listening = func(int) bool {
		time.Sleep(60 * time.Millisecond) // past the grace period
		return true
	}
	done := make(chan KillReply, 1)
	go func() {
		_, out := call(http.MethodPost, "/api/listeners/kill", killRequest(port, "S", false, ""))
		done <- decodeKill(t, out)
	}()
	<-inLookup
	s.EndKills()
	if r := <-done; r.Code != KillCancelled {
		t.Fatalf("kill cancelled during the lookup: %+v, want %s", r, KillCancelled)
	}
}
