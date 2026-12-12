package supervisor

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/padmk/portside/internal/config"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/padmk/portside/internal/shim"
	"github.com/padmk/portside/internal/supervisor/loop"
	"github.com/padmk/portside/internal/supervisor/shimclient"
)

// The test binary is also the shim and its gate, as the installed
// executable is: the host's launches run it as "shim <dir>".
func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "shim-gate":
			os.Exit(shim.GateMain(os.Args[2:]))
		case "shim":
			os.Exit(shim.Main(os.Args[2:]))
		case "listen":
			os.Exit(listenMain(os.Args[2:]))
		}
	}
	os.Exit(m.Run())
}

// hostBound is how long any one wait in the host's tests may take.
const hostBound = 20 * time.Second

func soon() time.Time { return time.Now().Add(hostBound) }

// stepClock moves only when the test advances it, and its timers never
// fire: a timer is stepped only because the host found it due when an
// input woke it.
type stepClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *stepClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *stepClock) Timer(time.Duration) (<-chan time.Time, func() bool) {
	return nil, func() bool { return false }
}

func (c *stepClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// TestDueTimerBeforeLaterInput: the shutdown's deadline falls due while
// its final save is out, and the save's success arrives after that. The
// input wakes the host, which steps the due deadline first: the shutdown
// is answered by its deadline, not by the late save.
func TestDueTimerBeforeLaterInput(t *testing.T) {
	clk := &stepClock{now: time.Unix(1000, 0)}
	saving, release := make(chan struct{}), make(chan struct{})
	save := func(s loop.Save) error {
		if s.Final {
			close(saving)
			<-release
		}
		return nil
	}
	h := newHost(hostConfig{Clock: clk, Save: save},
		loop.Config{Servers: []loop.ServerDef{{Name: "web", Enabled: true}}, Epoch: "e"}, nil, nil)
	defer func() { _ = h.close(soon()) }()

	shut := make(chan loop.Outcome, 1)
	go func() {
		o, err := h.ask(soon(), func(w loop.WaiterID) loop.Event { return loop.Shutdown{Waiter: w} })
		if err != nil {
			o = loop.Outcome{Err: err.Error()}
		}
		shut <- o
	}()
	select {
	case <-saving:
	case <-time.After(hostBound):
		t.Fatal("the final save did not start")
	}
	clk.advance(time.Duration(loop.ShutdownMargin) + time.Second)
	close(release)
	select {
	case o := <-shut:
		if o.Kind != loop.SaveFailed || o.Err != loop.ErrDeadlineNoSave {
			t.Fatalf("shutdown: %+v, want the answer of its deadline", o)
		}
	case <-time.After(hostBound):
		t.Fatal("the shutdown was not answered")
	}
}

// hostEnv is a shims directory with the hooks of a daemon: the last image
// saved and every run's display.
type hostEnv struct {
	root, shims string

	mu    sync.Mutex
	image *loop.Image
	out   map[loop.RunID]*strings.Builder
}

// newHostEnv makes a shims directory under $TMPDIR, not t.TempDir(), so a
// run's socket path stays under macOS's limit. Its parent is the
// servers' working directory and holds their logs. On cleanup the
// leaders and shims its runs left are killed.
func newHostEnv(t *testing.T) *hostEnv {
	t.Helper()
	if runtime.GOOS == "linux" {
		if cg, err := os.ReadFile("/proc/self/cgroup"); err != nil || shim.InService(string(cg)) {
			t.Skip("plain launches are refused here")
		}
	}
	root, err := os.MkdirTemp("", "sv")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	if err := os.Mkdir(filepath.Join(root, "logs"), 0o700); err != nil {
		t.Fatal(err)
	}
	e := &hostEnv{root: root, shims: filepath.Join(root, "shims"), out: map[loop.RunID]*strings.Builder{}}
	t.Cleanup(e.reap)
	return e
}

// reap kills the leader and the shim of every run directory left, each
// checked by its start stamp: processes this test's hosts started.
func (e *hostEnv) reap() {
	entries, _ := os.ReadDir(e.shims)
	for _, d := range entries {
		dir := filepath.Join(e.shims, d.Name())
		if data, err := os.ReadFile(filepath.Join(dir, shim.ChildFile)); err == nil {
			var child shim.Child
			if json.Unmarshal(data, &child) == nil {
				killStamped(shim.Proc{PID: child.PID, Start: child.Start})
			}
		}
		if p, err := shimclient.ReadHint(dir); err == nil {
			_ = unix.Kill(p.PID, unix.SIGCONT)
			killStamped(p)
		}
	}
}

func killStamped(p shim.Proc) {
	if start, _, err := shim.ProcState(p.PID); err == nil && start == p.Start {
		_ = unix.Kill(p.PID, unix.SIGKILL)
	}
}

func (e *hostEnv) save(s loop.Save) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	img := s.Image
	e.image = &img
	return nil
}

func (e *hostEnv) saved() *loop.Image {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.image
}

func (e *hostEnv) output(run loop.RunID, _ string, p []byte, _ bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.out[run] == nil {
		e.out[run] = &strings.Builder{}
	}
	e.out[run].Write(p)
}

func (e *hostEnv) text(run loop.RunID) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.out[run] == nil {
		return ""
	}
	return e.out[run].String()
}

var webDefs = []loop.ServerDef{{Name: "web", Enabled: true, Digest: "1"}}

// host starts a host over the env's shims directory, its inventory and
// img, whose servers run argv.
func (e *hostEnv) host(t *testing.T, epoch string, img *loop.Image, argv ...string) *host {
	t.Helper()
	entries, err := shimclient.Inventory(e.shims)
	if err != nil {
		t.Fatal(err)
	}
	spec := func(loop.RunID, loop.Launch) func() (shim.Spec, *loop.StageFailure) {
		return func() (shim.Spec, *loop.StageFailure) {
			return shim.Spec{
				Argv: argv, Env: []string{"PATH=/usr/bin:/bin", "HOME=" + e.root}, Dir: e.root,
				Cols: 80, Rows: 24, LogDir: filepath.Join(e.root, "logs"), LogLimit: 1 << 20, Banner: "banner\n",
			}, nil
		}
	}
	boot, _ := shimclient.BootID()
	h := newHost(hostConfig{
		Shims: e.shims, Exe: os.Args[0], Launcher: shimclient.Launcher{Mode: shim.LaunchPlain}, Boot: boot,
		Spec: spec, Save: e.save, Output: e.output,
	}, loop.Config{Servers: webDefs, Restore: true, Epoch: epoch, Boot: boot}, img, entries)
	t.Cleanup(func() { _ = h.close(soon()) })
	return h
}

func ask(t *testing.T, h *host, what string, mk func(loop.WaiterID) loop.Event) {
	t.Helper()
	o, err := h.ask(soon(), mk)
	if err != nil || o.Kind != loop.OK {
		t.Fatalf("%s: %+v, %v", what, o, err)
	}
}

// awaitView waits, on the snapshots' change signal, for a snapshot whose
// first view cond accepts.
func awaitView(t *testing.T, h *host, what string, cond func(loop.View) bool) loop.View {
	t.Helper()
	timeout := time.After(hostBound)
	for {
		s := h.snapshot()
		if len(s.Views) > 0 && cond(s.Views[0]) {
			return s.Views[0]
		}
		select {
		case <-s.Changed():
		case <-timeout:
			t.Fatalf("timed out waiting for %s; last %+v", what, s.Views)
		}
	}
}

func eventuallyTrue(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(hostBound)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func gone(path string) bool {
	_, err := os.Stat(path)
	return errors.Is(err, os.ErrNotExist)
}

func heldRun(t *testing.T, h *host, id loop.RunID) bool {
	t.Helper()
	held, err := call(h, soon(), func(h *host) bool {
		r, ok := h.st.Run(id)
		return ok && r.Held && r.Phase == loop.Live
	})
	if err != nil {
		t.Fatal(err)
	}
	return held
}

// TestHostRunsServersOnShims: a server starts, stops and starts again on
// real shims; the daemon detaches; a second host over the same
// directories adopts the run (held and running, its earlier output as the
// display's seed, no second launch), and Shutdown{All} stops it.
func TestHostRunsServersOnShims(t *testing.T) {
	e := newHostEnv(t)
	argv := []string{"sh", "-c", `echo hello-from-run; exec sleep 60`}
	h := e.host(t, "a", nil, argv...)
	start := func(w loop.WaiterID) loop.Event {
		return loop.Start{Name: "web", Record: hostRecord(h, "web"), Waiter: w}
	}

	ask(t, h, "start", start)
	first := awaitView(t, h, "running", func(v loop.View) bool { return v.Status == loop.Running }).Run
	eventuallyTrue(t, "the output", func() bool { return strings.Contains(e.text(first), "hello-from-run") })
	ask(t, h, "stop", func(w loop.WaiterID) loop.Event {
		return loop.Stop{Name: "web", Record: hostRecord(h, "web"), Waiter: w}
	})
	if v := awaitView(t, h, "stopped", func(v loop.View) bool { return v.Run == "" }); v.Status != loop.Stopped {
		t.Fatalf("after the stop: %+v", v)
	}
	eventuallyTrue(t, "the stopped run's removal", func() bool { return gone(runDir(e.shims, first)) })

	ask(t, h, "start again", start)
	id := awaitView(t, h, "running again", func(v loop.View) bool { return v.Status == loop.Running }).Run
	if id == first || id == "" {
		t.Fatalf("second run %q, first %q", id, first)
	}
	if !heldRun(t, h, id) {
		t.Fatal("the running run is not held")
	}
	ask(t, h, "detach", func(w loop.WaiterID) loop.Event { return loop.Shutdown{Waiter: w} })
	if err := h.close(soon()); err != nil {
		t.Fatal(err)
	}
	img := e.saved()
	if img == nil || len(img.Wanted) != 1 {
		t.Fatalf("saved image %+v, want web wanted", img)
	}

	next := e.host(t, "b", img, argv...)
	if v := awaitView(t, next, "the adopted run", func(v loop.View) bool { return v.Status == loop.Running }); v.Run != id {
		t.Fatalf("adopted %+v, want run %s", v, id)
	}
	eventuallyTrue(t, "the held session", func() bool { return heldRun(t, next, id) })
	if !strings.Contains(e.text(id), "hello-from-run") {
		t.Fatalf("display %q, want the run's earlier output as its seed", e.text(id))
	}
	if entries, _ := os.ReadDir(e.shims); len(entries) != 1 {
		t.Fatalf("%d run directories, want only the adopted one", len(entries))
	}
	ask(t, next, "stop-all", func(w loop.WaiterID) loop.Event { return loop.Shutdown{Waiter: w, All: true} })
	eventuallyTrue(t, "the stopped run's removal", func() bool { return gone(runDir(e.shims, id)) })
}

// TestStopAllOffline: with no daemon, StopAll stops a detached run
// through the loop, settles it and reports nothing left.
func TestStopAllOffline(t *testing.T) {
	e := newHostEnv(t)
	h := e.host(t, "a", nil, "sleep", "60")
	ask(t, h, "start", func(w loop.WaiterID) loop.Event {
		return loop.Start{Name: "web", Record: hostRecord(h, "web"), Waiter: w}
	})
	id := awaitView(t, h, "running", func(v loop.View) bool { return v.Status == loop.Running }).Run
	ask(t, h, "detach", func(w loop.WaiterID) loop.Event { return loop.Shutdown{Waiter: w} })
	if err := h.close(soon()); err != nil {
		t.Fatal(err)
	}
	dir := runDir(e.shims, id)
	if len(shimclient.LivePids(dir)) == 0 {
		t.Fatal("the detached run is not alive")
	}

	v := StopAll(StopAllConfig{Shims: e.shims, Servers: webDefs, Image: e.saved(), Save: e.save, Deadline: soon()})
	if !v.OK() {
		t.Fatalf("stop-all: %+v, %v", v.Left, v.Err)
	}
	if !gone(dir) {
		t.Fatal("the run's directory is left")
	}
}

// TestReadyLogFromLogStart: the ready scan starts at child.json's
// logStart, after the banner, so a banner line that matches does not
// count; the server's own line, after input on the run's session, does.
func TestReadyLogFromLogStart(t *testing.T) {
	e := newHostEnv(t)
	h := e.host(t, "a", nil, "sh", "-c", `read l; echo ready; exec sleep 60`)
	ask(t, h, "start", func(w loop.WaiterID) loop.Event {
		return loop.Start{Name: "web", Record: hostRecord(h, "web"), Waiter: w}
	})
	id := awaitView(t, h, "running", func(v loop.View) bool { return v.Status == loop.Running }).Run
	// The banner is "banner"; this server's ready line is "ready" and
	// "banner" would match a scan from before logStart.
	matched := make(chan struct{})
	err := h.watchReady(soon(), id, func(line string) bool {
		line = strings.TrimSpace(line)
		return line == "ready" || line == "banner"
	}, func() { close(matched) })
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-matched:
		t.Fatal("the banner's line matched")
	case <-time.After(300 * time.Millisecond):
	}
	sent, err := call(h, soon(), func(h *host) error {
		c := h.terminal(hostRecord(h, "web"), id)
		if c == nil {
			return errors.New("no session")
		}
		return c.Input([]byte("go\n"))
	})
	if err != nil || sent != nil {
		t.Fatal(err, sent)
	}
	select {
	case <-matched:
	case <-time.After(hostBound):
		t.Fatal("the ready line did not match")
	}
}

// TestAnswerFollowsItsSnapshot: a caller woken by its answer reads the
// views the answering step produced, also while the shell is still
// taking in the snapshot.
func TestAnswerFollowsItsSnapshot(t *testing.T) {
	var taken sync.Mutex
	took := false
	changed := func(s *hostSnapshot) {
		if _, ok := s.view("api"); ok {
			time.Sleep(50 * time.Millisecond) // the shell takes its time
			taken.Lock()
			took = true
			taken.Unlock()
		}
	}
	h := newHost(hostConfig{Changed: changed},
		loop.Config{Servers: []loop.ServerDef{{Name: "web", Enabled: true}}, Epoch: "e"}, nil, nil)
	defer func() { _ = h.close(soon()) }()
	defs := []loop.ServerDef{{Name: "web", Enabled: true}, {Name: "api", Enabled: true}}
	ask(t, h, "the reload", func(w loop.WaiterID) loop.Event {
		return loop.Reload{Servers: defs, Global: &config.Config{}, Waiter: w}
	})
	taken.Lock()
	defer taken.Unlock()
	if !took {
		t.Fatal("the reload was answered before its snapshot was taken in")
	}
}

func TestStagePublishesRunBeforeSpec(t *testing.T) {
	var published loop.RunID
	seen := make(chan bool, 1)
	h := newHost(hostConfig{
		Changed: func(s *hostSnapshot) {
			v, _ := s.view("web")
			published = v.Run
		},
		Spec: func(run loop.RunID, _ loop.Launch) func() (shim.Spec, *loop.StageFailure) {
			seen <- run != "" && published == run
			return func() (shim.Spec, *loop.StageFailure) {
				return shim.Spec{}, &loop.StageFailure{Text: "busy", PortBusy: true}
			}
		},
	}, loop.Config{Servers: webDefs, Epoch: "e"}, nil, nil)
	defer func() { _ = h.close(soon()) }()
	o, err := h.ask(soon(), func(w loop.WaiterID) loop.Event {
		return loop.Start{Name: "web", Record: hostRecord(h, "web"), Waiter: w}
	})
	if err != nil || o.Kind != loop.PortBusy {
		t.Fatalf("start: %+v, %v", o, err)
	}
	select {
	case ok := <-seen:
		if !ok {
			t.Fatal("spec was requested before the run was published")
		}
	default:
		t.Fatal("the spec was not requested")
	}
}

// A snapshot a reader keeps is not changed by the steps that publish after
// it: the reader goes on reading it while the host publishes new views.
func TestPublishedSnapshotIsNotChangedByLaterSteps(t *testing.T) {
	h := newHost(hostConfig{}, loop.Config{Servers: webDefs, Epoch: "e"}, nil, nil)
	defer func() { _ = h.close(soon()) }()
	kept := h.snapshot()
	views, runs := len(kept.Views), len(kept.Runs)
	done := make(chan struct{})
	read := make(chan struct{})
	go func() {
		defer close(read)
		for {
			select {
			case <-done:
				return
			default:
			}
			for _, v := range kept.Views {
				_ = kept.Runs[v.Run]
			}
		}
	}()
	defs := append([]loop.ServerDef(nil), webDefs...)
	for i := range 20 {
		defs = append(defs, loop.ServerDef{Name: fmt.Sprintf("s%d", i), Enabled: true})
		next := slices.Clone(defs)
		ask(t, h, "reload", func(w loop.WaiterID) loop.Event {
			return loop.Reload{Servers: next, Global: &config.Config{}, Waiter: w}
		})
	}
	close(done)
	<-read
	if len(kept.Views) != views || len(kept.Runs) != runs {
		t.Fatalf("the kept snapshot changed: %d views and %d runs, want %d and %d", len(kept.Views), len(kept.Runs), views, runs)
	}
	if got := len(h.snapshot().Views); got != len(defs) {
		t.Fatalf("the host published %d views, want %d", got, len(defs))
	}
}

// hostRecord is the id of the record name resolves to in the host's last
// snapshot: the record a request made now is decided for.
func hostRecord(h *host, name string) loop.RecordID {
	v, _ := h.snapshot().view(name)
	return v.ID
}
