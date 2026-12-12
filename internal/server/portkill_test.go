package server

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/padmk/portside/internal/api"
	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/holder"
	"github.com/padmk/portside/internal/ports"
	"github.com/padmk/portside/internal/supervisor"
)

// fakeHolder is a foreign process on a port as a kill action's fake system
// shows it, with the signals it got. A test replaces the process that has
// the pid by setting start (its identity token), command and cwd.
type fakeHolder struct {
	mu           sync.Mutex
	pid          int
	start        string
	command, cwd string
	// unnamed: the command cannot be read.
	unnamed bool
	// readCwd runs inside the directory lookup, after the fake has read it.
	readCwd func()
	signals []syscall.Signal
	free    bool // the port is free
	// gone frees the port on SIGTERM (or SIGKILL with killOnly).
	gone, killOnly bool
}

func (h *fakeHolder) Signal(sig syscall.Signal) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.signals = append(h.signals, sig)
	if h.gone && (!h.killOnly || sig == syscall.SIGKILL) {
		h.free = true
	}
	return nil
}

func (h *fakeHolder) Close() {}

func (h *fakeHolder) sent() []syscall.Signal {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.signals)
}

// system is a kill system in which h holds port, with real process
// identities left out: the pid's token is h.start and a held process is h.
func (h *fakeHolder) system(port int) killSystem {
	return killSystem{
		holder: func(_ context.Context, p, pid int) (ports.Listener, bool) {
			h.mu.Lock()
			defer h.mu.Unlock()
			ok := p == port && pid == h.pid && !h.free
			return ports.Listener{Port: p, PID: pid, Command: "holder"}, ok
		},
		owner: func(_ context.Context, p int) (ports.Listener, bool) {
			h.mu.Lock()
			defer h.mu.Unlock()
			return ports.Listener{Port: p, PID: h.pid, Command: "holder"}, p == port && !h.free
		},
		listening: func(int) bool {
			h.mu.Lock()
			defer h.mu.Unlock()
			return !h.free
		},
		procs: holder.Procs{
			Token: func(pid int) string {
				h.mu.Lock()
				defer h.mu.Unlock()
				if pid != h.pid {
					return ""
				}
				return h.start
			},
			Command: func(int) string {
				h.mu.Lock()
				defer h.mu.Unlock()
				if h.unnamed {
					return ""
				}
				return cmp.Or(h.command, "holder")
			},
			Cwds: func(_ context.Context, pids []int) map[int]string {
				h.mu.Lock()
				out := map[int]string{}
				if slices.Contains(pids, h.pid) && h.cwd != "" {
					out[h.pid] = h.cwd
				}
				read := h.readCwd
				h.mu.Unlock()
				if read != nil {
					read()
				}
				return out
			},
			Hold: func(pid int) (holder.Held, string, bool) {
				h.mu.Lock()
				defer h.mu.Unlock()
				return h, h.start, pid == h.pid
			},
		},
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

func killRequest(port int, start string, force bool) string {
	b, _ := json.Marshal(api.KillRequest{Port: port, PID: fakePID, Start: start, Force: force})
	return string(b)
}

func decodeKill(t *testing.T, out []byte) api.KillReply {
	t.Helper()
	var r api.KillReply
	if err := json.Unmarshal(out, &r); err != nil {
		t.Fatalf("reply %s: %v", out, err)
	}
	return r
}

// A holder that ends on SIGTERM frees the port: the reply says free and
// the action starts nothing, also not the server configured for the port.
func TestKillFreesThePortAndStartsNothing(t *testing.T) {
	port := freePort(t)
	s, sup, call := newAPIServer(t, killConfig(t, port), nil)
	h := &fakeHolder{pid: fakePID, start: "S", gone: true}
	s.killSys = h.system(port)
	code, out := call(http.MethodPost, "/api/listeners/kill", killRequest(port, "S", false))
	if r := decodeKill(t, out); code != http.StatusOK || r.Code != api.KillFree {
		t.Fatalf("kill: %d %s", code, out)
	}
	if got := h.sent(); !slices.Equal(got, []syscall.Signal{syscall.SIGTERM}) {
		t.Fatalf("signals: %v", got)
	}
	time.Sleep(100 * time.Millisecond)
	if v := viewNamed(t, sup, "web"); v.Status != api.Stopped || v.Wanted || v.PID != 0 {
		t.Fatalf("web after the kill: %s, wanted %v, pid %d", v.Status, v.Wanted, v.PID)
	}
}

// A request that still asks for a start once the port is free (thenStart,
// from a client of API 2) is refused before any signal, naming the
// separate Start; one with an empty thenStart is an ordinary kill.
func TestKillRefusesThenStartBeforeAnySignal(t *testing.T) {
	port := freePort(t)
	s, sup, call := newAPIServer(t, killConfig(t, port), nil)
	h := &fakeHolder{pid: fakePID, start: "S", gone: true}
	s.killSys = h.system(port)
	body := fmt.Sprintf(`{"port":%d,"pid":%d,"start":"S","thenStart":"web"}`, port, fakePID)
	code, out := call(http.MethodPost, "/api/listeners/kill", body)
	if r := decodeKill(t, out); code != http.StatusBadRequest || r.Code != api.KillRefused || !strings.Contains(r.Error, "separate Start") {
		t.Fatalf("kill with thenStart: %d %s", code, out)
	}
	if got := h.sent(); len(got) != 0 {
		t.Fatalf("signals for a refused request: %v", got)
	}
	if v := viewNamed(t, sup, "web"); v.Wanted || v.PID != 0 {
		t.Fatalf("web after the refused request: %s, wanted %v", v.Status, v.Wanted)
	}
	body = fmt.Sprintf(`{"port":%d,"pid":%d,"start":"S","thenStart":""}`, port, fakePID)
	if code, out := call(http.MethodPost, "/api/listeners/kill", body); code != http.StatusOK {
		t.Fatalf("kill with an empty thenStart: %d %s", code, out)
	}
}

// The action never escalates on its own: a holder that outlasts SIGTERM is
// reported busy with its holder, and only a request with force sends
// SIGKILL.
func TestKillDoesNotEscalateByItself(t *testing.T) {
	port := freePort(t)
	s, _, call := newAPIServer(t, killConfig(t, port), nil)
	h := &fakeHolder{pid: fakePID, start: "S", gone: true, killOnly: true}
	s.killSys = h.system(port)
	code, out := call(http.MethodPost, "/api/listeners/kill", killRequest(port, "S", false))
	r := decodeKill(t, out)
	if code != http.StatusConflict || r.Code != api.KillBusy || r.Holder == nil || r.Holder.PID != fakePID {
		t.Fatalf("kill of a holder that ignores SIGTERM: %d %s", code, out)
	}
	if got := h.sent(); !slices.Equal(got, []syscall.Signal{syscall.SIGTERM}) {
		t.Fatalf("signals without force: %v", got)
	}
	code, out = call(http.MethodPost, "/api/listeners/kill", killRequest(port, "S", true))
	if r := decodeKill(t, out); code != http.StatusOK || r.Code != api.KillFree {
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
	code, out := call(http.MethodPost, "/api/listeners/kill", killRequest(port, "S", false))
	if r := decodeKill(t, out); code != http.StatusConflict || r.Code != api.KillChanged {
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
	start := holder.HostProcs().Token(pid)
	if start == "" {
		t.Fatal("no token for a running process")
	}
	s.killSys = h.system(port)
	s.killSys.holder = func(_ context.Context, p, q int) (ports.Listener, bool) {
		return ports.Listener{Port: p, PID: q, Command: "sleep"}, p == port && q == pid
	}
	s.killSys.procs = holder.HostProcs()
	body := fmt.Sprintf(`{"port":%d,"pid":%d,"start":%q}`, port, pid, start+"0")
	code, out = call(http.MethodPost, "/api/listeners/kill", body)
	if r := decodeKill(t, out); code != http.StatusConflict || r.Code != api.KillChanged {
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
	waitView(t, sup, "web", "running", func(v api.View) bool { return v.PID != 0 })
	pid := viewNamed(t, sup, "web").PID
	start := holder.HostProcs().Token(pid)
	h := &fakeHolder{pid: pid, start: start}
	s.killSys = h.system(port)
	s.killSys.procs.Hold = func(int) (holder.Held, string, bool) {
		t.Error("a managed holder was opened for a signal")
		return nil, "", false
	}
	s.killSys.listening = func(int) bool { return viewNamed(t, sup, "web").PID != 0 }
	s.killSys.owner = func(_ context.Context, p int) (ports.Listener, bool) {
		return ports.Listener{Port: p, PID: pid, Command: "sh"}, viewNamed(t, sup, "web").PID != 0
	}
	body := fmt.Sprintf(`{"port":%d,"pid":%d,"start":%q}`, port, pid, start)
	code, out := call(http.MethodPost, "/api/listeners/kill", body)
	if r := decodeKill(t, out); code != http.StatusOK || r.Code != api.KillFree {
		t.Fatalf("kill of a managed holder: %d %s", code, out)
	}
	if v := viewNamed(t, sup, "web"); v.Status != api.Stopped || v.Wanted {
		t.Fatalf("the managed holder after the kill: %s, wanted %v", v.Status, v.Wanted)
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
	waitView(t, sup, "web", "running", func(v api.View) bool { return v.PID != 0 })
	pid := viewNamed(t, sup, "web").PID
	start := holder.HostProcs().Token(pid)
	h := &fakeHolder{pid: pid, start: start}
	s.killSys = h.system(port)
	// The pid passes to another process right after the holder lookup.
	s.killSys.holder = func(_ context.Context, p, q int) (ports.Listener, bool) {
		h.mu.Lock()
		h.start = "recycled"
		h.mu.Unlock()
		return ports.Listener{Port: p, PID: q, Command: "sh"}, p == port && q == pid
	}
	body := fmt.Sprintf(`{"port":%d,"pid":%d,"start":%q}`, port, pid, start)
	code, out := call(http.MethodPost, "/api/listeners/kill", body)
	if r := decodeKill(t, out); code != http.StatusConflict || r.Code != api.KillChanged {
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
	code, out := call(http.MethodPost, "/api/listeners/kill", killRequest(port, "S", false))
	if r := decodeKill(t, out); code != http.StatusConflict || r.Code != api.KillBusy || r.Holder == nil || r.Holder.PID != fakePID {
		t.Fatalf("kill of an off-loopback holder that ignores SIGTERM: %d %s", code, out)
	}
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
	waitView(t, sup, "web", "started", func(v api.View) bool { return v.PID != 0 })
	old := viewNamed(t, sup, "web").PID
	port := freePort(t)
	h := &fakeHolder{pid: old, start: "S"}
	s.killSys = h.system(port)
	replacement := 0
	s.killSys.procs.Token = func(pid int) string {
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
	if r := decodeKill(t, out); code != http.StatusConflict || r.Code != api.KillChanged {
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
	code, out := call(http.MethodPost, "/api/listeners/kill", killRequest(port, "S", false))
	if elapsed := time.Since(at); elapsed > 500*time.Millisecond {
		t.Fatalf("the kill waited %s with a grace period of %s: %d %s", elapsed, s.killSys.grace, code, out)
	}
	if r := decodeKill(t, out); r.Code != api.KillBusy {
		t.Fatalf("kill with a holder that stays: %d %s", code, out)
	}
}

// gitWorktree creates a repository with a commit and a linked worktree and
// returns both directories.
func gitWorktree(t *testing.T) (main, worktree string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	root := t.TempDir()
	main, worktree = filepath.Join(root, "main"), filepath.Join(root, "feature")
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		cmd.Env = append(cmd.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	git("init", "--quiet", main)
	git("-C", main, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "--quiet", "--allow-empty", "-m", "init")
	git("-C", main, "worktree", "add", "--quiet", "-b", "feature", worktree)
	return main, worktree
}

// A kill on the port of a running worktree copy stops the copy as a Stop
// does, which removes a temporary server.
func TestKillOnAWorktreeCopysPortRemovesTheCopy(t *testing.T) {
	main, worktree := gitWorktree(t)
	cfg := killConfig(t, 0)
	cfg.OwnEnv = true
	cfg.Servers[0].Dir, cfg.Servers[0].Cmd = main, "exec sleep 30"
	s, sup, call := newAPIServer(t, cfg, nil)
	copy, err := sup.ForCheckout("web", worktree, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if err := sup.Start(copy, supervisor.StartOptions{}); err != nil {
		t.Fatal(err)
	}
	pid := viewNamed(t, sup, copy).PID
	if pid == 0 {
		t.Fatal("the copy did not start")
	}
	// The copy's process holds the port in the fake system; no listener is needed.
	const port = 30102
	holder := &fakeHolder{pid: pid, start: "copy"}
	s.killSys = holder.system(port)
	s.killSys.owner = func(context.Context, int) (ports.Listener, bool) { return ports.Listener{}, false }
	s.killSys.listening = func(int) bool { return false }
	if code, body := call(http.MethodPost, "/api/listeners/kill", fmt.Sprintf(`{"port":%d,"pid":%d,"start":%q}`, port, pid, holder.start)); code != http.StatusOK {
		t.Fatalf("kill on the copy's port: %d %s", code, body)
	}
	if sup.IsTemporary(copy) {
		t.Fatalf("the kill stopped %s but left it registered", copy)
	}
}

// A busy reply names one process: the command and directory it shows are
// read between two reads of the pid's token. When the pid passes to
// another process between the directory lookup and the second read, the
// holder shows neither and has no token, so no force kill can name it,
// and a force kill naming the first process signals nothing.
func TestBusyHolderOfAReusedPIDHasNoDirectoryOrToken(t *testing.T) {
	port := freePort(t)
	s, _, call := newAPIServer(t, killConfig(t, port), nil)
	h := &fakeHolder{pid: fakePID, start: "1765000000100000", command: "node", cwd: "/projects/a"}
	s.killSys = h.system(port)
	h.readCwd = func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.start == "1765000000100000" {
			h.start, h.command, h.cwd = "1765000000900000", "node", "/projects/b"
		}
	}
	code, out := call(http.MethodPost, "/api/listeners/kill", killRequest(port, "1765000000100000", false))
	r := decodeKill(t, out)
	if code != http.StatusConflict || r.Code != api.KillBusy || r.Holder == nil {
		t.Fatalf("kill of a holder that stays: %d %s", code, out)
	}
	if r.Holder.Cwd != "" || r.Holder.Start != "" || r.Holder.Command != "" || r.Holder.PID != fakePID {
		t.Fatalf("busy holder %+v, want pid %d with no directory, command or token", *r.Holder, fakePID)
	}
	code, out = call(http.MethodPost, "/api/listeners/kill", killRequest(port, "1765000000100000", true))
	if r := decodeKill(t, out); code != http.StatusConflict || r.Code != api.KillChanged {
		t.Fatalf("force kill naming the first process: %d %s", code, out)
	}
	if got := h.sent(); !slices.Equal(got, []syscall.Signal{syscall.SIGTERM}) {
		t.Fatalf("signals: %v, want only the first SIGTERM", got)
	}
}

// A confirmation names a process by its kernel start time at full
// precision: a busy holder confirmed for Force Kill is replaced on the same
// pid and port by a process that started within the same second (which a
// start time to the second, as ps prints it, cannot tell apart, also in
// the hour a DST change repeats), and the force kill signals nothing.
func TestForceKillSparesAReplacementStartedInTheSameSecond(t *testing.T) {
	port := freePort(t)
	s, _, call := newAPIServer(t, killConfig(t, port), nil)
	first := &fakeHolder{pid: fakePID, start: "1765000000100000", command: "node", cwd: "/projects/a"}
	s.killSys = first.system(port)
	code, out := call(http.MethodPost, "/api/listeners/kill", killRequest(port, first.start, false))
	r := decodeKill(t, out)
	if code != http.StatusConflict || r.Code != api.KillBusy || r.Holder == nil || r.Holder.Start != first.start || r.Holder.Cwd != "/projects/a" {
		t.Fatalf("kill of a holder that ignores SIGTERM: %d %s", code, out)
	}
	confirmed := *r.Holder
	// The first process ends; its pid and port pass to one started 0.8 s
	// after it.
	replacement := &fakeHolder{pid: fakePID, start: "1765000000900000", command: "node", cwd: "/projects/b"}
	s.killSys = replacement.system(port)
	code, out = call(http.MethodPost, "/api/listeners/kill", killRequest(port, confirmed.Start, true))
	if r := decodeKill(t, out); code != http.StatusConflict || r.Code != api.KillChanged {
		t.Fatalf("force kill confirmed for the first process: %d %s", code, out)
	}
	if got := replacement.sent(); len(got) != 0 {
		t.Fatalf("the replacement got %v", got)
	}
}

// A holder whose command cannot be read while it is held could be a
// protected process: it is refused and never signalled.
func TestKillRefusesAHolderWhoseCommandCannotBeRead(t *testing.T) {
	port := freePort(t)
	s, _, call := newAPIServer(t, killConfig(t, port), nil)
	h := &fakeHolder{pid: fakePID, start: "S", gone: true, unnamed: true}
	s.killSys = h.system(port)
	code, out := call(http.MethodPost, "/api/listeners/kill", killRequest(port, "S", true))
	if r := decodeKill(t, out); r.Code != api.KillRefused {
		t.Fatalf("kill: %d %s", code, out)
	}
	if got := h.sent(); len(got) != 0 {
		t.Fatalf("signals: %v", got)
	}
}
