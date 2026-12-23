package daemon_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/padmk/portside/internal/api"
	"github.com/padmk/portside/internal/app"
	"github.com/padmk/portside/internal/cli"
	"github.com/padmk/portside/internal/client"
	"github.com/padmk/portside/internal/daemon"
	"github.com/padmk/portside/internal/paths"
	"github.com/padmk/portside/internal/service"
	"github.com/padmk/portside/internal/shim"
	"github.com/padmk/portside/internal/stopmark"
	"github.com/padmk/portside/internal/supervisor/shimclient"
)

// The test binary is also the shim and its gate and the daemon a command
// starts, as the daemon's binary is, and a server that records the
// signals it gets.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "shim-gate":
			os.Exit(shim.GateMain(os.Args[2:]))
		case "shim":
			os.Exit(shim.Main(os.Args[2:]))
		case "signals":
			os.Exit(signalsMain(os.Args[2:]))
		case "count":
			os.Exit(countMain())
		case "client":
			os.Exit(clientMain(os.Args[2:]))
		case "daemon":
			// A daemon a command starts, as `portside daemon` does, of the
			// build buildEnv or buildFile names, if any.
			if v := os.Getenv(buildEnv); v != "" {
				app.Version = v
			} else if b, err := os.ReadFile(filepath.Join(filepath.Dir(paths.ConfigFile()), buildFile)); err == nil {
				app.Version = string(b)
			}
			os.Exit(cli.Main(os.Args[1:]))
		}
	}
	os.Exit(m.Run())
}

// signalsMain is a server: it listens on port args[0] unless it is 0,
// appends the name of every INT, TERM and HUP it gets to the file args[1],
// and runs until it is killed.
func signalsMain(args []string) int {
	if len(args) != 2 {
		return 2
	}
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	if args[0] != "0" {
		ln, err := net.Listen("tcp", "127.0.0.1:"+args[0])
		if err != nil {
			fmt.Println(err)
			return 1
		}
		go func() { _ = http.Serve(ln, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})) }()
	}
	fmt.Println("up")
	for s := range sigs {
		f, err := os.OpenFile(args[1], os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err == nil {
			fmt.Fprintln(f, s)
			f.Close()
		}
	}
	return 0
}

// bound is how long any one wait of these tests may take.
const bound = 30 * time.Second

// instance is an isolated daemon's config, state directory and port.
type instance struct {
	t     *testing.T
	cfg   string
	state string
	port  int
	work  string
}

// isolate points the daemon and the command line at a config and a state
// directory of their own. The state directory is under $TMPDIR, not
// t.TempDir(), so <state>/shims/<id>/sock stays within the socket path
// limit.
func isolate(t *testing.T) *instance {
	t.Helper()
	state, err := os.MkdirTemp("", "pd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(state) })
	dir := t.TempDir()
	in := &instance{t: t, cfg: filepath.Join(dir, app.ID+".toml"), state: state, port: freePort(t), work: dir}
	t.Setenv("HOME", dir)
	t.Setenv(app.Env("CONFIG"), in.cfg)
	t.Setenv(app.Env("STATE_DIR"), state)
	t.Setenv(app.Env("PORT"), strconv.Itoa(in.port))
	t.Cleanup(in.reap)
	t.Cleanup(service.ForgetOnDemand)
	return in
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// write writes the config: the daemon's port, restore, and servers, each
// a name and its own TOML lines.
func (in *instance) write(servers ...string) {
	in.t.Helper()
	text := fmt.Sprintf("root = %q\nport = %d\nshell = \"sh\"\nrestore = true\n", in.work, in.port)
	for _, s := range servers {
		text += s
	}
	if err := os.WriteFile(in.cfg, []byte(text), 0o600); err != nil {
		in.t.Fatal(err)
	}
}

// server is a server's config on port (0: none): it runs signalsMain,
// which listens there when listen is set and records its signals in
// <work>/<name>.signals. Extra lines follow.
func (in *instance) server(name string, port int, listen bool, extra string) string {
	exe, err := os.Executable()
	if err != nil {
		in.t.Fatal(err)
	}
	portLine, on := fmt.Sprintf("port = %d\n", port), 0
	if listen {
		on = port
	}
	return fmt.Sprintf("[servers.%s]\ndir = %q\ncmd = \"exec '%s' signals %d '%s'\"\n%s%s", name, in.work, exe, on, in.signalLog(name), portLine, extra)
}

func (in *instance) signalLog(name string) string { return filepath.Join(in.work, name+".signals") }

// signals returns what the server name recorded.
func (in *instance) signals(name string) string {
	data, _ := os.ReadFile(in.signalLog(name))
	return strings.TrimSpace(string(data))
}

// run starts a daemon in this process, as `portside daemon` does, and
// returns the channel its Run returns on.
func (in *instance) run() <-chan error {
	errc := make(chan error, 1)
	go func() { errc <- daemon.Run(in.cfg) }()
	return errc
}

// serve starts a daemon and waits until it answers.
func (in *instance) serve() (*client.Client, <-chan error) {
	in.t.Helper()
	errc := in.run()
	c := client.New(in.port)
	deadline := time.Now().Add(bound)
	for {
		h, err := c.Ping(context.Background())
		if err == nil && h.Verified {
			return c, errc
		}
		select {
		case err := <-errc:
			in.t.Fatalf("the daemon ended before it served: %v", err)
		case <-time.After(50 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			in.t.Fatalf("the daemon does not answer: %v", err)
		}
	}
}

// command runs the command line as a user does and fails the test when it
// fails.
func (in *instance) command(args ...string) {
	in.t.Helper()
	if code := cli.Main(args); code != 0 {
		in.t.Fatalf("%s %s exited %d", app.ID, strings.Join(args, " "), code)
	}
}

// ended waits for a daemon's Run to return.
func (in *instance) ended(errc <-chan error) {
	in.t.Helper()
	select {
	case err := <-errc:
		if err != nil {
			in.t.Fatalf("the daemon ended with %v", err)
		}
	case <-time.After(bound):
		in.t.Fatal("the daemon did not end")
	}
}

// views reads the servers the daemon shows.
func views(t *testing.T, c *client.Client) []api.View {
	t.Helper()
	var st api.State
	if err := c.Do(context.Background(), http.MethodGet, "/api/state", nil, &st); err != nil {
		t.Fatal(err)
	}
	return st.Servers
}

// await waits until the view of name satisfies ok and returns it.
func await(t *testing.T, c *client.Client, name, what string, ok func(api.View) bool) api.View {
	t.Helper()
	deadline := time.Now().Add(bound)
	var last api.View
	for time.Now().Before(deadline) {
		for _, v := range views(t, c) {
			if v.Name == name {
				last = v
				if ok(v) {
					return v
				}
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s did not become %s: %+v", name, what, last)
	return last
}

func running(v api.View) bool { return v.Status == api.Running && v.PID != 0 }

// runDirs lists the run directories with the server each belongs to.
func (in *instance) runDirs() map[string]string {
	out := map[string]string{}
	entries, _ := os.ReadDir(paths.ShimsDir(in.state))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if spec, err := shimclient.ReadSpec(filepath.Join(paths.ShimsDir(in.state), e.Name())); err == nil {
			out[e.Name()] = spec.Server
		}
	}
	return out
}

// kill ends the processes of a run directory: its child's group and its
// shim, each checked by its start time.
func (in *instance) kill(id string) {
	dir := filepath.Join(paths.ShimsDir(in.state), id)
	if data, err := os.ReadFile(filepath.Join(dir, shim.ChildFile)); err == nil {
		var child shim.Child
		if json.Unmarshal(data, &child) == nil {
			if start, _, err := shim.ProcState(child.PID); err == nil && start == child.Start {
				_ = unix.Kill(-child.PID, unix.SIGKILL)
			}
		}
	}
	if p, err := shimclient.ReadHint(dir); err == nil {
		if start, _, err := shim.ProcState(p.PID); err == nil && start == p.Start {
			_ = unix.Kill(p.PID, unix.SIGCONT)
			_ = unix.Kill(p.PID, unix.SIGKILL)
		}
	}
}

// reap ends every process a run directory of this instance names.
func (in *instance) reap() {
	for id := range in.runDirs() {
		in.kill(id)
	}
}

// alive reports whether pid is a live process, a zombie not counted.
func alive(pid int) bool {
	_, zombie, err := shim.ProcState(pid)
	return err == nil && !zombie
}

// `daemon stop` detaches: the servers keep running and are not signalled,
// and the next daemon adopts them with the same processes, ready, and
// restores the wanted server that has no live run. `daemon stop --all`
// then stops every one of them.
func TestDaemonStopDetachesAndTheNextDaemonAdopts(t *testing.T) {
	in := isolate(t)
	pa, pb := freePort(t), freePort(t)
	in.write(in.server("a", pa, true, ""), in.server("b", pb, true, ""))
	c, first := in.serve()
	for _, name := range []string{"a", "b"} {
		if err := c.Do(context.Background(), http.MethodPost, "/api/servers/"+name+"/start", nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	a := await(t, c, "a", "running", running)
	b := await(t, c, "b", "running", running)

	// The CLI says the servers keep running, never that they stopped.
	if code, stdout, stderr := in.commandOutput("daemon", "stop"); code != 0 || !strings.Contains(stdout, "The daemon stopped. 2 servers keep running; `"+app.ID+" daemon stop --all` stops them too.") {
		t.Fatalf("daemon stop exited %d and printed %q %q", code, stdout, stderr)
	}
	in.ended(first)
	if m := stopmark.Read(); m != stopmark.Detach {
		t.Fatalf("the stop marker is %s, want detach", m)
	}
	if !alive(a.PID) || !alive(b.PID) {
		t.Fatalf("a detach ended a server: a alive %v, b alive %v", alive(a.PID), alive(b.PID))
	}
	// b has no live run when the next daemon starts, as if it had ended
	// with its directory while no daemon ran.
	for id, srv := range in.runDirs() {
		if srv == "b" {
			in.kill(id)
			if err := os.RemoveAll(filepath.Join(paths.ShimsDir(in.state), id)); err != nil {
				t.Fatal(err)
			}
		}
	}

	_ = stopmark.ClearForStart() // an explicit start
	c, second := in.serve()
	adopted := await(t, c, "a", "running", running)
	if adopted.PID != a.PID {
		t.Errorf("a runs as pid %d after the restart, want the adopted %d", adopted.PID, a.PID)
	}
	restored := await(t, c, "b", "restored", func(v api.View) bool { return running(v) && v.PID != b.PID })
	if got := in.signals("a"); got != "" {
		t.Errorf("a got signals across the detach and the adoption: %q", got)
	}

	in.command("daemon", "stop", "--all")
	in.ended(second)
	if alive(adopted.PID) || alive(restored.PID) {
		t.Errorf("after stop --all: a alive %v, b alive %v", alive(adopted.PID), alive(restored.PID))
	}
	if left := in.runDirs(); len(left) != 0 {
		for id := range left {
			if pids := shimclient.LivePids(filepath.Join(paths.ShimsDir(in.state), id)); len(pids) > 0 {
				t.Errorf("run %s still has processes %v after stop --all", id, pids)
			}
		}
	}
}

// A run a previous daemon left holds its port while it lives: a daemon
// that starts with a config that leaves a server's port automatic does
// not give that port to the server, nor offer it for a new one.
func TestDaemonStartKeepsALiveRunsPortFromAutomaticPorts(t *testing.T) {
	in := isolate(t)
	// The first automatic port, which the live run takes.
	held := 3001
	if ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(held)); err != nil {
		t.Skipf("port %d is in use here", held)
	} else {
		ln.Close()
	}
	// x does not listen, so only its run reserves the port.
	in.write(in.server("x", held, false, "stop_timeout = \"20s\"\n"))
	c, first := in.serve()
	if err := c.Do(context.Background(), http.MethodPost, "/api/servers/x/start", nil, nil); err != nil {
		t.Fatal(err)
	}
	x := await(t, c, "x", "running", func(v api.View) bool { return v.PID != 0 })
	in.command("daemon", "stop")
	in.ended(first)

	// x is gone from the config, and y has no port: an automatic one.
	in.write(fmt.Sprintf("[servers.y]\ndir = %q\ncmd = \"sleep 600\"\n", in.work))
	_ = stopmark.ClearForStart()
	c, second := in.serve()
	defer func() {
		in.command("daemon", "stop", "--all")
		in.ended(second)
	}()
	if !alive(x.PID) {
		t.Fatal("x's run ended before the check")
	}
	y := await(t, c, "y", "listed", func(api.View) bool { return true })
	if y.Port == held {
		t.Errorf("y was given port %d, which x's live run holds", held)
	}
	var free struct {
		Port int `json:"port"`
	}
	if err := c.Do(context.Background(), http.MethodGet, "/api/free-port", nil, &free); err != nil {
		t.Fatal(err)
	}
	if free.Port == held {
		t.Errorf("the free port offered is %d, which x's live run holds", held)
	}
	if data, _ := os.ReadFile(in.cfg); strings.Contains(string(data), "port = "+strconv.Itoa(held)) {
		t.Errorf("the config saves port %d, which x's live run holds:\n%s", held, data)
	}
}

// A stop marker that says `detach` ends a daemon the service manager
// starts before it serves; an explicit start removes it first.
func TestDetachMarkerEndsAManagedStart(t *testing.T) {
	in := isolate(t)
	in.write()
	if err := stopmark.MarkDetach(); err != nil {
		t.Fatal(err)
	}
	in.ended(in.run())
	if _, err := os.Stat(filepath.Join(in.state, "state.json")); err == nil {
		t.Fatal("a start the marker refused went on to write the state")
	}
	if stopmark.Read() != stopmark.Detach {
		t.Fatal("a managed start removed the marker")
	}
	// `daemon start` is explicit: it removes the marker and the daemon
	// serves.
	in.command("daemon", "start")
	if stopmark.Stopped() {
		t.Fatal("an explicit start left the marker")
	}
	in.command("daemon", "stop")
	deadline := time.Now().Add(bound)
	for client.DaemonRunning() && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
}

// `daemon stop` creates the marker only when there is none, so it never
// replaces an `all`.
func TestDetachMarkerNeverReplacesAll(t *testing.T) {
	isolate(t)
	if err := stopmark.MarkAll(); err != nil {
		t.Fatal(err)
	}
	if err := stopmark.MarkDetach(); err != nil {
		t.Fatalf("MarkDetach over all: %v", err)
	}
	if m := stopmark.Read(); m != stopmark.All {
		t.Fatalf("the marker is %s after a detach over all, want all", m)
	}
}
