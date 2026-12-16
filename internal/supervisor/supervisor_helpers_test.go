package supervisor

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/padmk/portside/internal/api"
	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/shim"
	"github.com/padmk/portside/internal/supervisor/loop"
)

// The test binary is also the shim and its gate, as the installed
// executable is, and a server ("listen").
//
// Each test runs in parallel (t.Parallel), as its daemon, state directory,
// servers and ports are its own, except a test that changes process-wide
// state (the environment, hookTimeout) or reads it whole (the goroutines in
// TestReadinessChecksEndWithTheirRun). Tests using freePort also run
// serially so other parallel tests cannot take the port before the bind.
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

// soon is the deadline of one wait in a test.
func soon() time.Time { return time.Now().Add(20 * time.Second) }

// stateDir is a state directory for a test daemon: short, since its shims'
// sockets live in it and a socket path has about 104 bytes.
func stateDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "ps")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// openAt is a supervisor for cfg in state with the inventory read there,
// as a daemon's start opens it.
func openAt(cfg *config.Config, state string) *Supervisor {
	return Open(cfg, state, ReadInventory(state))
}

// apply applies cfg as a reload of the file revision already applied
// does: running servers whose launch changed restart, dropped ones stop.
func (s *Supervisor) apply(cfg *config.Config) {
	rev, _ := s.ConfigRead()
	s.ApplyRead(cfg, rev, "", Rename{})
}

// testSupervisor is a daemon for cfg in state, with the login environment
// already read; it shuts down when the test ends.
func testSupervisor(t *testing.T, cfg *config.Config, state string) *Supervisor {
	t.Helper()
	s := openAt(cfg, state)
	s.env.Store(os.Environ())
	t.Cleanup(func() { s.Shutdown(nil) })
	return s
}

// lifecycleSupervisor is a daemon with one server, web, running script.
func lifecycleSupervisor(t *testing.T, script, restart string) *Supervisor {
	t.Helper()
	cfg := &config.Config{Shell: "sh", Port: 19000, Servers: []config.Server{{Name: "web", Cmd: script, Dir: t.TempDir(), Enabled: true, Restart: restart, Stop: time.Second}}}
	return testSupervisor(t, cfg, stateDir(t))
}

// recFor is the shell's record of name; a test changes its definition
// before a start to change what the start launches.
func (s *Supervisor) recFor(name string) *rec {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recs[name]
}

// viewOf is name's view, or a zero view when the daemon does not list it.
func viewOf(s *Supervisor, name string) api.View {
	for _, v := range s.Snapshot(19000) {
		if v.Name == name {
			return v
		}
	}
	return api.View{}
}

// waitFor waits up to 10 s for cond.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// startOnceNotBusy starts name, sending the Start again while it is
// answered busy, as a client does, and fails the test on any other error.
func startOnceNotBusy(t *testing.T, s *Supervisor, name string) {
	t.Helper()
	var err error
	waitFor(t, "a Start of "+name+" that is not busy", func() bool {
		err = s.Start(name, StartOptions{})
		return !errors.Is(err, ErrBusy)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// loopViewOf is the loop's view of name.
func loopViewOf(s *Supervisor, name string) loop.View {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, _ := s.snap.View(name)
	return v
}

// listenMain is the test binary as a server: "listen <port>" answers HTTP
// on 127.0.0.1:port with 200; each SIGUSR1 closes the listener, or opens
// it again. The process runs until it is ended.
func listenMain(args []string) int {
	if len(args) != 1 {
		return 2
	}
	usr1 := make(chan os.Signal, 1)
	signal.Notify(usr1, syscall.SIGUSR1)
	for {
		ln, err := net.Listen("tcp", "127.0.0.1:"+args[0])
		if err != nil {
			fmt.Println(err)
			return 1
		}
		go func() { _ = http.Serve(ln, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})) }()
		fmt.Println("listening")
		<-usr1
		_ = ln.Close()
		fmt.Println("closed")
		<-usr1
	}
}

// listenCmd is a server command that runs listenMain on {PORT}.
func listenCmd(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return "exec '" + exe + "' listen {PORT}"
}

// freePort is a loopback port nothing listens on.
func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// bareSupervisor is a daemon for cfg in state that reads the login
// environment when asked; it shuts down when the test ends.
func bareSupervisor(t *testing.T, cfg *config.Config, state string) *Supervisor {
	t.Helper()
	s := openAt(cfg, state)
	t.Cleanup(func() { s.Shutdown(nil) })
	return s
}

// afterReboot is a new state directory holding state's file as a daemon
// of an earlier boot left it.
func afterReboot(t *testing.T, state string) string {
	t.Helper()
	st, _, err := readStateFile(statePath(state))
	if err != nil {
		t.Fatal(err)
	}
	st.Boot = "an-earlier-boot"
	next := stateDir(t)
	if err := writeState(statePath(next), st); err != nil {
		t.Fatal(err)
	}
	return next
}

// editWeb applies a config in which edit changed web's definition.
func editWeb(s *Supervisor, edit func(*config.Server)) {
	cfg := *s.Config()
	cfg.Servers = slices.Clone(cfg.Servers)
	for i := range cfg.Servers {
		if cfg.Servers[i].Name == "web" {
			edit(&cfg.Servers[i])
		}
	}
	s.apply(&cfg)
}

// serverNamed is the history the state file keeps for the record of name.
func serverNamed(st persisted, name string) exitState {
	for _, es := range st.Servers {
		if es.Name == name {
			return es
		}
	}
	return exitState{}
}

// wantedNames are the names of the records the state file wants running.
func wantedNames(st persisted) []string {
	var out []string
	for _, id := range st.Running {
		out = append(out, st.Servers[id].Name)
	}
	return out
}

// hooksOf is what the latest snapshot holds of name's hook results: the
// zero value for none.
func hooksOf(s *Supervisor, name string) loop.HookState {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, _ := s.snapViewLocked(name)
	return v.Hooks
}

// drainOutbox waits until the loop has taken every queued hook or schedule
// result, so the snapshot shows them.
func drainOutbox(t *testing.T, s *Supervisor) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		idle := len(s.outbox) == 0 && !s.flushing
		s.mu.Unlock()
		if idle {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("the queued hook and schedule results were not taken by the loop")
}

// reportCrash counts a crash of name's record in the loop, as a crash report
// does, and waits until the snapshot shows it.
func reportCrash(t *testing.T, s *Supervisor, name string) {
	t.Helper()
	s.mu.Lock()
	s.tellLocked(loop.HookCrashed{Record: s.recordIDLocked(name), Since: time.Now().UnixNano()})
	s.mu.Unlock()
	drainOutbox(t, s)
	if got := hooksOf(s, name).Streak; got != 1 {
		t.Fatalf("the streak of %s is %d after a crash, want 1", name, got)
	}
}

// untilReady are the options of a start or restart that waits up to d
// for the run it admitted to be ready.
func untilReady(d time.Duration) StartOptions { return StartOptions{UntilReady: true, Timeout: d} }
