package daemon_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/padmk/portside/internal/api"
	"github.com/padmk/portside/internal/app"
	"github.com/padmk/portside/internal/client"
	"github.com/padmk/portside/internal/paths"
	"github.com/padmk/portside/internal/shim"
	"github.com/padmk/portside/internal/stopmark"
	"github.com/padmk/portside/internal/supervisor/shimclient"
)

// End to end with real shims and daemons as processes of their own
// (design v3, section 16.2). Each test runs in its own state directory on
// a free port, and ends every process it started.

// buildEnv names the version a daemon process of this test binary
// reports: a second build of the same protocol level. Without it the file
// buildFile next to the config names it, for a daemon that a command
// starts: launchd hands that one no variable of the test's.
var buildEnv = app.Env("E2E_BUILD_VERSION")

const buildFile = "build-version"

// countMain is a server that prints 1, 2, 3, ... one line every few
// milliseconds until it is killed.
func countMain() int {
	for n := 1; ; n++ {
		fmt.Println(n)
		time.Sleep(5 * time.Millisecond)
	}
}

// daemonProc is a daemon this test started as a process of its own.
type daemonProc struct {
	cmd  *exec.Cmd
	log  string
	done chan struct{}
	err  error
}

// spawn starts `<test binary> daemon` in a session of its own, as the
// service manager does, reporting version build ("" for the binary's own).
// The process is killed at the end of the test if it still runs.
func (in *instance) spawn(build string) *daemonProc {
	in.t.Helper()
	exe, err := os.Executable()
	if err != nil {
		in.t.Fatal(err)
	}
	out, err := os.CreateTemp(in.work, "daemon-*.log")
	if err != nil {
		in.t.Fatal(err)
	}
	defer out.Close()
	cmd := exec.Command(exe, "daemon")
	cmd.Env = append(os.Environ(), buildEnv+"="+build)
	cmd.Stdout, cmd.Stderr = out, out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		in.t.Fatal(err)
	}
	p := &daemonProc{cmd: cmd, log: out.Name(), done: make(chan struct{})}
	go func() { p.err = cmd.Wait(); close(p.done) }()
	in.t.Cleanup(func() {
		select {
		case <-p.done:
		default:
			// Our own unreaped child: the pid is still this process.
			_ = cmd.Process.Kill()
			<-p.done
		}
	})
	return p
}

// output is what the daemon process printed.
func (p *daemonProc) output() string {
	data, _ := os.ReadFile(p.log)
	return string(data)
}

// kill9 ends the daemon process with SIGKILL and waits for its end.
func (p *daemonProc) kill9(t *testing.T) {
	t.Helper()
	if err := p.cmd.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	p.exited(t)
}

// exited waits for the daemon process to end.
func (p *daemonProc) exited(t *testing.T) {
	t.Helper()
	select {
	case <-p.done:
	case <-time.After(bound):
		t.Fatalf("the daemon process %d did not end:\n%s", p.cmd.Process.Pid, p.output())
	}
}

// health waits until a daemon serves this instance's port, verified, and
// returns its answer. It fails early when p, if given, ends first.
func (in *instance) health(p *daemonProc) (*client.Client, client.Health) {
	in.t.Helper()
	c := client.New(in.port)
	deadline := time.Now().Add(bound)
	for {
		h, err := c.Ping(context.Background())
		if err == nil && h.Verified {
			return c, h
		}
		if p != nil {
			select {
			case <-p.done:
				in.t.Fatalf("the daemon ended before it served (%v):\n%s", p.err, p.output())
			default:
			}
		}
		if time.Now().After(deadline) {
			in.t.Fatalf("no daemon answers: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// endDaemons stops whatever daemon holds this instance's state lock and
// is not this test process (one a command started), at the end of the
// test: SIGKILL to the pid the lock holder wrote, while it holds the lock.
func (in *instance) endDaemons() {
	in.t.Cleanup(func() {
		lock := filepath.Join(in.state, paths.LockName)
		for deadline := time.Now().Add(bound); paths.LockHeld(lock) && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			data, err := os.ReadFile(lock)
			if err != nil {
				continue
			}
			if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && pid > 1 && pid != os.Getpid() && paths.LockHeld(lock) {
				_ = unix.Kill(pid, unix.SIGKILL)
			}
		}
	})
}

// action posts a server action and fails the test when it fails.
func action(t *testing.T, c *client.Client, name, what string) {
	t.Helper()
	if err := c.Do(context.Background(), http.MethodPost, "/api/servers/"+name+"/"+what, nil, nil); err != nil {
		t.Fatalf("%s %s: %v", what, name, err)
	}
}

func started(v api.View) bool { return v.PID != 0 }

// sleeper is the config of server name, a process that ends at the first
// signal of a stop and has no port.
func (in *instance) sleeper(name string) string {
	return fmt.Sprintf("[servers.%s]\ndir = %q\ncmd = \"exec sleep 600\"\nport = 0\n", name, in.work)
}

// runOf is the run directory of server name, "" when it has none.
func (in *instance) runOf(name string) string {
	for id, srv := range in.runDirs() {
		if srv == name {
			return id
		}
	}
	return ""
}

// shimOf is the shim process of run id, checked by its start stamp.
func (in *instance) shimOf(id string) int {
	in.t.Helper()
	p, err := shimclient.ReadHint(filepath.Join(paths.ShimsDir(in.state), id))
	if err != nil {
		in.t.Fatal(err)
	}
	if start, _, err := shim.ProcState(p.PID); err != nil || start != p.Start {
		in.t.Fatalf("the shim of run %s (pid %d) is not running", id, p.PID)
	}
	return p.PID
}

// numbers are the counts countMain printed to server name's log, in order.
func (in *instance) numbers(name string) []int {
	in.t.Helper()
	segs, _ := filepath.Glob(filepath.Join(paths.LogDir(in.state), name+".*.log"))
	gen := func(p string) int {
		n, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(filepath.Base(p), name+"."), ".log"))
		return n
	}
	slices.SortFunc(segs, func(a, b string) int { return gen(a) - gen(b) })
	var out []int
	for _, seg := range segs {
		data, err := os.ReadFile(seg)
		if err != nil {
			in.t.Fatal(err)
		}
		for line := range strings.SplitSeq(string(data), "\n") {
			if n, err := strconv.Atoi(strings.TrimSpace(line)); err == nil {
				out = append(out, n)
			}
		}
	}
	return out
}

// counted waits until server name printed more than n numbers and
// returns how many it printed.
func (in *instance) counted(name string, n int) int {
	in.t.Helper()
	deadline := time.Now().Add(bound)
	for {
		if got := len(in.numbers(name)); got > n {
			return got
		}
		if time.Now().After(deadline) {
			in.t.Fatalf("%s printed no more than %d numbers", name, n)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// `kill -9` of the daemon leaves its servers running and their output
// complete: the next daemon adopts the same process, and the log holds
// every number the server printed, also those printed while no daemon ran.
func TestDaemonKill9KeepsTheServerAndEveryLine(t *testing.T) {
	in := isolate(t)
	exe, _ := os.Executable()
	in.write(fmt.Sprintf("[servers.seq]\ndir = %q\ncmd = \"exec '%s' count\"\nport = 0\n", in.work, exe))
	first := in.spawn("")
	c, _ := in.health(first)
	action(t, c, "seq", "start")
	before := await(t, c, "seq", "started", started)
	n := in.counted("seq", 20)

	first.kill9(t)
	// It keeps printing while no daemon runs.
	n = in.counted("seq", n+50)
	second := in.spawn("")
	c, _ = in.health(second)
	after := await(t, c, "seq", "adopted", started)
	if after.PID != before.PID {
		t.Fatalf("seq runs as pid %d after kill -9 of the daemon, want the same %d", after.PID, before.PID)
	}
	in.counted("seq", n+50)
	action(t, c, "seq", "stop")
	await(t, c, "seq", "stopped", func(v api.View) bool { return v.PID == 0 && v.Status != api.Stopping })
	gone(t, before.PID)

	got := in.numbers("seq")
	for i, v := range got {
		if v != i+1 {
			t.Fatalf("the log has %d where %d belongs (%d numbers in all): a line went missing", v, i+1, len(got))
		}
	}
	in.command("daemon", "stop")
	second.exited(t)
}

// A Stop that answered survives a crash of the daemon right after it:
// the next daemon, which restores the servers it finds wanted, leaves the
// stopped one stopped and adopts the other.
func TestStopSurvivesADaemonCrash(t *testing.T) {
	in := isolate(t)
	in.write(in.sleeper("a"), in.sleeper("b"))
	first := in.spawn("")
	c, _ := in.health(first)
	action(t, c, "a", "start")
	action(t, c, "b", "start")
	a := await(t, c, "a", "started", started)
	b := await(t, c, "b", "started", started)
	action(t, c, "a", "stop")
	gone(t, a.PID)

	first.kill9(t)
	second := in.spawn("")
	c, _ = in.health(second)
	if v := await(t, c, "b", "adopted", started); v.PID != b.PID {
		t.Errorf("b runs as pid %d after the crash, want the same %d", v.PID, b.PID)
	}
	// The next daemon restores what it restores while it starts; b's
	// adoption shows that start has finished.
	if v := await(t, c, "a", "stopped", func(v api.View) bool { return v.Status == api.Stopped }); v.PID != 0 {
		t.Errorf("a runs as pid %d after its Stop and a crash of the daemon", v.PID)
	}
	if got := in.runOf("a"); got != "" {
		t.Errorf("a has run %s after its Stop and a crash of the daemon", got)
	}
	in.command("daemon", "stop", "--all")
	second.exited(t)
	gone(t, b.PID)
}

// Group actions pass through the CLI parser, signed API and real shims.
// Restart replaces only the selected runs, leaving other groups alone.
func TestCLIGroupLifecycle(t *testing.T) {
	in := isolate(t)
	in.endDaemons()
	const group = "group = \"stack\"\nready_after = \"20ms\"\n"
	in.write(in.sleeper("web")+group, in.sleeper("worker")+group, in.sleeper("other"))
	first := in.spawn("")
	c, _ := in.health(first)
	in.command("up", "--wait", "stack", "other")
	web := await(t, c, "web", "running", running)
	worker := await(t, c, "worker", "running", running)
	other := await(t, c, "other", "running", running)

	in.command("restart", "--wait", "stack")
	for _, before := range []api.View{web, worker} {
		after := await(t, c, before.Name, "running", running)
		if after.PID == before.PID {
			t.Fatalf("group restart left %s on its original PID %d", before.Name, before.PID)
		}
	}
	in.command("down", "stack")
	stopped := views(t, c)
	if len(stopped) != 3 {
		t.Fatalf("group stop changed the list of configured servers: got %d", len(stopped))
	}
	for _, v := range stopped {
		if v.Name != "other" && (v.PID != 0 || v.Wanted || v.Status != api.Stopped) {
			t.Fatalf("group stop left %s running or wanted", v.Name)
		}
	}
	if v := await(t, c, "other", "running", running); v.PID != other.PID {
		t.Fatal("group action replaced a server outside the group")
	}
	in.command("daemon", "stop", "--all")
	first.exited(t)
}

// An update restarts onto a second build: `daemon restart` replaces the
// daemon, the new build serves, and the servers run on with the same
// processes and no signal.
func TestDaemonRestartOntoASecondBuildKeepsServers(t *testing.T) {
	in := isolate(t)
	in.endDaemons()
	in.write(in.server("a", freePort(t), true, "stop_timeout = \"1s\"\n"))
	first := in.spawn("0.13.0")
	c, h := in.health(first)
	if h.Version != "0.13.0" {
		t.Fatalf("the first daemon reports %s", h.Version)
	}
	action(t, c, "a", "start")
	a := await(t, c, "a", "running", running)

	// The installed binary is now the second build; the restart starts it.
	if err := os.WriteFile(filepath.Join(filepath.Dir(in.cfg), buildFile), []byte("0.13.1"), 0o600); err != nil {
		t.Fatal(err)
	}
	in.command("daemon", "restart")
	first.exited(t)
	c, h = in.health(nil)
	if h.Version != "0.13.1" {
		t.Fatalf("after the restart the daemon reports %s, want the second build 0.13.1", h.Version)
	}
	if v := await(t, c, "a", "running", running); v.PID != a.PID {
		t.Errorf("a runs as pid %d after the update, want %d", v.PID, a.PID)
	}
	if got := in.signals("a"); got != "" {
		t.Errorf("a got signals across the update: %q", got)
	}
	in.command("daemon", "stop", "--all")
	gone(t, a.PID)
}

// `kill -9` of a shim: a server that the hangup ends is a crash of its
// run and ends; one that ignores the hangup lives on and is shown with
// its processes, never restarted next to them.
func TestShimKill9WithDefaultAndHangupIgnoringServers(t *testing.T) {
	in := isolate(t)
	in.write(
		in.sleeper("plain")+"restart = \"no\"\n",
		in.server("deaf", 0, false, "restart = \"on-failure\"\nready_log = \"up\"\n"),
	)
	c, errc := in.serve()
	action(t, c, "plain", "start")
	action(t, c, "deaf", "start")
	plain := await(t, c, "plain", "started", started)
	// signalsMain prints "up" after installing its hangup handler.
	// A PID alone can still be the shell before exec.
	deaf := await(t, c, "deaf", "ready", running)
	deafRun := in.runOf("deaf")
	for _, name := range []string{"plain", "deaf"} {
		pid := in.shimOf(in.runOf(name))
		if err := unix.Kill(pid, unix.SIGKILL); err != nil {
			t.Fatal(err)
		}
		gone(t, pid)
	}

	gone(t, plain.PID)
	v := await(t, c, "plain", "crashed", func(v api.View) bool { return v.PID == 0 && v.Status == api.Crashed })
	if v.ExitCode != nil {
		t.Errorf("plain's exit code is %d; a lost shim leaves it unknown", *v.ExitCode)
	}

	// deaf keeps running: its run is held with its processes, and no new
	// run starts next to it, though its restart policy would restart a crash.
	time.Sleep(time.Second)
	if !alive(deaf.PID) {
		t.Fatal("deaf ended, though it ignores the hangup")
	}
	if got := in.runDirs(); len(got) != 1 || got[deafRun] != "deaf" {
		t.Errorf("run directories %v, want only deaf's %s", got, deafRun)
	}
	if left := shimclient.LivePids(filepath.Join(paths.ShimsDir(in.state), deafRun)); !slices.Contains(left, deaf.PID) {
		t.Errorf("deaf's run lists processes %v, want its pid %d among them", left, deaf.PID)
	}
	if !strings.Contains(in.signals("deaf"), "hangup") {
		t.Errorf("deaf recorded %q, want the hangup of its lost terminal", in.signals("deaf"))
	}
	in.command("daemon", "stop")
	in.ended(errc)
}

// stateServer is a record of state.json.
type stateServer struct {
	Name    string `json:"name"`
	Crashes int    `json:"crashes"`
}

// saved reads the record of server name from state.json.
func (in *instance) saved(name string) stateServer {
	in.t.Helper()
	data, err := os.ReadFile(filepath.Join(in.state, "state.json"))
	if err != nil {
		in.t.Fatal(err)
	}
	var st struct {
		Servers map[string]stateServer `json:"servers"`
	}
	if err := json.Unmarshal(data, &st); err != nil {
		in.t.Fatal(err)
	}
	for _, s := range st.Servers {
		if s.Name == name {
			return s
		}
	}
	in.t.Fatalf("state.json has no record of %s:\n%s", name, data)
	return stateServer{}
}

// copyDir copies the run directory src to dst, without its socket.
func copyDir(t *testing.T, src, dst string) {
	t.Helper()
	if err := os.MkdirAll(dst, 0o700); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(src, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dst, e.Name()), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// A server that exits while no daemon runs is settled by the next one:
// its exit is applied once and its directory goes. The settlement's cuts
// are then replayed from a copy of that directory: a crash after T2
// (exit saved, no F4) applies nothing again, and one after T3 or in T5
// (F4 there, or a trash directory) is swept.
func TestServerExitWhileNoDaemonRunsIsSettledOnce(t *testing.T) {
	in := isolate(t)
	trigger := filepath.Join(in.work, "exit-now")
	in.write(fmt.Sprintf("[servers.x]\ndir = %q\ncmd = \"while [ ! -e '%s' ]; do sleep 0.05; done; exit 3\"\nport = 0\nrestart = \"no\"\n", in.work, trigger))
	c, errc := in.serve()
	action(t, c, "x", "start")
	x := await(t, c, "x", "started", started)
	id := in.runOf("x")
	run := filepath.Join(paths.ShimsDir(in.state), id)
	shimPid := in.shimOf(id)
	in.command("daemon", "stop")
	in.ended(errc)

	if err := os.WriteFile(trigger, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	gone(t, x.PID)
	gone(t, shimPid)
	if _, err := os.Stat(filepath.Join(run, shim.EndFile)); err != nil {
		t.Fatalf("the shim left no end.json for an exit while no daemon ran: %v", err)
	}
	ended := filepath.Join(in.work, "ended-run")
	copyDir(t, run, ended)

	settle := func(what string) {
		t.Helper()
		_ = stopmark.ClearForStart()
		c, errc := in.serve()
		v := await(t, c, "x", "crashed", func(v api.View) bool { return v.Status == api.Crashed })
		if v.ExitCode == nil || *v.ExitCode != 3 {
			t.Errorf("%s: x shows exit code %v, want 3", what, v.ExitCode)
		}
		for deadline := time.Now().Add(bound); len(in.runDirs()) > 0; time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s: run directories left: %v", what, in.runDirs())
			}
		}
		in.command("daemon", "stop")
		in.ended(errc)
		if got := in.saved("x").Crashes; got != 1 {
			t.Errorf("%s: state.json counts %d crashes of x, want the one exit applied once", what, got)
		}
		if left, _ := os.ReadDir(paths.ShimsDir(in.state)); len(left) != 0 {
			t.Errorf("%s: the shims directory still holds %d entries", what, len(left))
		}
	}
	settle("the exit while no daemon ran")

	// A crash between T2 and T3: the exit is saved, the directory has no F4.
	copyDir(t, ended, run)
	settle("a crash after T2")

	// A crash between T3 and T4, or in T5 after the rename to trash.
	copyDir(t, ended, run)
	if _, err := shimclient.CreateSettled(run); err != nil {
		t.Fatal(err)
	}
	copyDir(t, ended, filepath.Join(paths.ShimsDir(in.state), ".trash-"+id))
	settle("a crash after T3 and in T5")
}

// A daemon killed inside a start leaves the state of one of d1 to d4;
// each is rebuilt from a run directory of the kind the cut leaves, with
// the spec the daemon wrote. d1 (staging) is swept and the server
// restored; d2 (published, never ran) is settled and the server
// restored; d3 and d4 (a shim that runs alone) are adopted with the same
// process. d0 (intent saved, no directory) is the restore of
// TestDaemonStopDetachesAndTheNextDaemonAdopts.
func TestDaemonKilledInAStartAtD1ToD4(t *testing.T) {
	in := isolate(t)
	in.write(in.server("a", 0, false, ""))
	c, errc := in.serve()
	action(t, c, "a", "start")
	first := await(t, c, "a", "started", started)
	shims := paths.ShimsDir(in.state)
	spec, err := shimclient.ReadSpec(filepath.Join(shims, in.runOf("a")))
	if err != nil {
		t.Fatal(err)
	}
	in.command("daemon", "stop")
	in.ended(errc)
	// clear ends every run and removes its directory, as if the server had
	// ended and been settled while no daemon ran.
	clear := func() {
		t.Helper()
		for id := range in.runDirs() {
			in.kill(id)
			if err := os.RemoveAll(filepath.Join(shims, id)); err != nil {
				t.Fatal(err)
			}
		}
	}
	clear()
	gone(t, first.PID)

	// next starts a daemon on the cut and returns a's view once it runs,
	// then detaches.
	next := func(cut string) api.View {
		t.Helper()
		_ = stopmark.ClearForStart()
		c, errc := in.serve()
		v := await(t, c, "a", "running after "+cut, started)
		for _, e := range mustReadDir(t, shims) {
			if strings.HasPrefix(e.Name(), ".") {
				t.Errorf("%s: %s was not swept", cut, e.Name())
			}
		}
		if n := len(in.runDirs()); n != 1 {
			t.Errorf("%s: %d run directories, want the one run of a", cut, n)
		}
		in.command("daemon", "stop")
		in.ended(errc)
		return v
	}
	stage := func() *shimclient.Staged {
		t.Helper()
		s := spec
		s.ID = fmt.Sprintf("%016x", rand.Uint64())
		st, err := shimclient.Stage(shims, s)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}

	// d1: staged, not published.
	stage().CloseLock()
	if v := next("d1"); v.PID == first.PID {
		t.Fatal("d1: a was not restored")
	}
	clear()

	// d2: published, the shim never started.
	st := stage()
	if err := st.Publish(); err != nil {
		t.Fatal(err)
	}
	st.CloseLock()
	never := st.ID
	if v := next("d2"); in.runOf("a") == never {
		t.Fatalf("d2: a's run is still the one that never ran (pid %d)", v.PID)
	}
	clear()

	// d3 and d4: the shim was started, the daemon died before its hello.
	st = stage()
	if err := st.Publish(); err != nil {
		t.Fatal(err)
	}
	launcher, err := shimclient.DetectLauncher(in.state)
	if err != nil {
		t.Fatal(err)
	}
	exe, _ := os.Executable()
	p, err := launcher.Start(exe, st)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = p.Wait() }()
	alone := st.ID
	var child shim.Child
	for deadline := time.Now().Add(bound); ; time.Sleep(20 * time.Millisecond) {
		if data, err := os.ReadFile(filepath.Join(shims, alone, shim.ChildFile)); err == nil && json.Unmarshal(data, &child) == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the shim started alone wrote no child.json")
		}
	}
	if v := next("d3/d4"); v.PID != child.PID || in.runOf("a") != alone {
		t.Errorf("d3/d4: a runs as pid %d in run %s, want the shim's own %d in %s", v.PID, in.runOf("a"), child.PID, alone)
	}
	if got := in.signals("a"); got != "" {
		t.Errorf("signals reached a across the cuts: %q", got)
	}
}

func mustReadDir(t *testing.T, dir string) []os.DirEntry {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

// Five shims stopped with SIGSTOP hold nothing up: other servers start,
// stop and restart while they hang, and the state answers.
func TestStoppedShimsDoNotHoldUpOthers(t *testing.T) {
	in := isolate(t)
	var servers []string
	for i := range 7 {
		servers = append(servers, in.sleeper(fmt.Sprintf("s%d", i)))
	}
	in.write(servers...)
	c, errc := in.serve()
	for i := range 7 {
		action(t, c, fmt.Sprintf("s%d", i), "start")
	}
	var stopped []int
	for i := range 7 {
		await(t, c, fmt.Sprintf("s%d", i), "started", started)
	}
	for i := range 5 {
		pid := in.shimOf(in.runOf(fmt.Sprintf("s%d", i)))
		if err := unix.Kill(pid, unix.SIGSTOP); err != nil {
			t.Fatal(err)
		}
		stopped = append(stopped, pid)
	}
	t.Cleanup(func() {
		for _, pid := range stopped {
			_ = unix.Kill(pid, unix.SIGCONT)
		}
	})

	timed := func(what string, f func()) {
		t.Helper()
		began := time.Now()
		f()
		if took := time.Since(began); took > 10*time.Second {
			t.Errorf("%s took %v while five shims were stopped", what, took)
		}
	}
	timed("stop s5", func() {
		action(t, c, "s5", "stop")
		await(t, c, "s5", "stopped", func(v api.View) bool { return v.PID == 0 && v.Status == api.Stopped })
	})
	timed("start s5", func() {
		action(t, c, "s5", "start")
		await(t, c, "s5", "started", started)
	})
	old := await(t, c, "s6", "started", started).PID
	timed("restart s6", func() {
		action(t, c, "s6", "restart")
		await(t, c, "s6", "restarted", func(v api.View) bool { return v.PID != 0 && v.PID != old })
	})
	timed("state", func() { views(t, c) })

	for _, pid := range stopped {
		_ = unix.Kill(pid, unix.SIGCONT)
	}
	in.command("daemon", "stop")
	in.ended(errc)
}

// Two daemons started together: one serves, the other exits at once and
// says why.
func TestTwoDaemonsStartedTogether(t *testing.T) {
	in := isolate(t)
	in.write()
	a, b := in.spawn(""), in.spawn("")
	c, h := in.health(nil)
	var winner, loser *daemonProc
	switch h.PID {
	case a.cmd.Process.Pid:
		winner, loser = a, b
	case b.cmd.Process.Pid:
		winner, loser = b, a
	default:
		t.Fatalf("pid %d serves, neither of the two daemons", h.PID)
	}
	loser.exited(t)
	if loser.err != nil {
		t.Errorf("the second daemon exited with %v; it should exit cleanly so the service manager does not retry", loser.err)
	}
	if out := loser.output(); !strings.Contains(out, "already running") {
		t.Errorf("the second daemon did not say why it ended:\n%s", out)
	}
	if again, err := c.Ping(context.Background()); err != nil || again.PID != winner.cmd.Process.Pid {
		t.Errorf("the serving daemon changed: %+v, %v", again, err)
	}
	in.command("daemon", "stop")
	winner.exited(t)
}

// A stop-all racing starts ends every run: a start admitted before the
// stop closed admission is stopped too (known limit L1), and nothing runs
// after the stop-all reports success.
func TestStopAllRacingStarts(t *testing.T) {
	in := isolate(t)
	in.write(in.sleeper("a"), in.sleeper("b"))
	c, errc := in.serve()
	action(t, c, "a", "start")
	await(t, c, "a", "started", started)

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for _, name := range []string{"a", "b"} {
		wg.Go(func() {
			for ctx.Err() == nil {
				rctx, rcancel := context.WithTimeout(ctx, time.Second)
				_ = c.Do(rctx, http.MethodPost, "/api/servers/"+name+"/restart", nil, nil)
				rcancel()
				time.Sleep(10 * time.Millisecond)
			}
		})
	}
	time.Sleep(200 * time.Millisecond)
	code, stdout, stderr := in.commandOutput("daemon", "stop", "--all")
	cancel()
	wg.Wait()
	in.ended(errc)
	if code != 0 {
		t.Fatalf("stop --all racing starts exited %d: %s%s", code, stdout, stderr)
	}
	for id := range in.runDirs() {
		if live := shimclient.LivePids(filepath.Join(paths.ShimsDir(in.state), id)); len(live) > 0 {
			t.Errorf("run %s has processes %v after a stop-all that succeeded", id, live)
		}
	}
	if client.DaemonRunning() {
		t.Error("a daemon runs after the stop-all")
	}
}

// gone waits until pid has ended.
func gone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(bound)
	for alive(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("pid %d still runs", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
