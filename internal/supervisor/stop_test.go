package supervisor

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/padmk/portside/internal/api"
	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/supervisor/loop"
)

// slowStop is a server that takes a second to exit after Ctrl-C and records
// every Ctrl-C it gets in the file named by $INTS.
const slowStop = `trap 'echo int >> "$INTS"; sleep 1; exit 0' INT; echo up; while :; do sleep 0.1; done`

// upLine is the line the servers above print once their traps are set; the
// command echoed before their output contains "up" too.
const upLine = "\nup\r\n"

// leaderBye starts a command whose leader says bye and exits on Ctrl-C;
// byeLine is what it says.
const (
	leaderBye = `trap 'echo bye; exit 0' INT; `
	byeLine   = "\nbye\r\n"
)

func slowStopSupervisor(t *testing.T) (*Supervisor, string) {
	t.Helper()
	s := lifecycleSupervisor(t, slowStop, config.RestartNo)
	ints := filepath.Join(t.TempDir(), "ints")
	editWeb(s, func(sv *config.Server) { sv.Env = map[string]string{"INTS": ints} })
	return s, ints
}

func waitStatus(t *testing.T, s *Supervisor, name string, want api.Status) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		st := viewOf(s, name).Status
		if st == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s is %s, not %s; log: %q", name, st, want, s.Snapshot(19000)[0].Tail)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// ups waits until name's output holds n lines saying its traps are set.
func ups(t *testing.T, s *Supervisor, name string, n int) {
	t.Helper()
	lb, _ := s.Logs(name)
	waitFor(t, "the traps of run "+strconv.Itoa(n), func() bool { return strings.Count(string(lb.Raw()), upLine) >= n })
}

// stopInBackground asks for a Stop of name and returns once it is
// stopping; the Stop's error arrives on the channel.
func stopInBackground(t *testing.T, s *Supervisor, name string) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- s.Stop(name) }()
	waitStatus(t, s, name, api.Stopping)
	return done
}

// A Start or a Restart while the server is stopping is answered busy and
// leaves the Stop effective; a Start once the Stop has answered starts it.
func TestStartWhileStopping(t *testing.T) {
	s, _ := slowStopSupervisor(t)
	if err := s.Start("web", StartOptions{}); err != nil {
		t.Fatal(err)
	}
	ups(t, s, "web", 1)
	stopped := stopInBackground(t, s, "web")
	if err := s.Start("web", StartOptions{}); !errors.Is(err, ErrBusy) {
		t.Fatalf("a Start while stopping returned %v, want busy", err)
	}
	if err := s.Restart("web", StartOptions{}); !errors.Is(err, ErrBusy) {
		t.Fatalf("a Restart while stopping returned %v, want busy", err)
	}
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	if v := s.Snapshot(19000)[0]; v.PID != 0 || v.Wanted || v.Status != api.Stopped {
		t.Fatalf("the busy requests did not leave the Stop effective: %+v", v)
	}
	if err := s.Start("web", StartOptions{}); err != nil {
		t.Fatal(err)
	}
	ups(t, s, "web", 2)
}

// Shutdown leaves a server that a Stop is ending to that Stop: a second
// Ctrl-C would abort a graceful stop such as docker compose's.
func TestShutdownDuringStopSendsOneInterrupt(t *testing.T) {
	s, ints := slowStopSupervisor(t)
	// Ctrl-C is only counted, so the stop goes on to SIGTERM after its
	// grace period and an interrupt meanwhile is seen.
	editWeb(s, func(sv *config.Server) {
		sv.Cmd = `trap 'echo int >> "$INTS"' INT; trap 'exit 0' TERM; echo up; while :; do sleep 0.1; done`
	})
	if err := s.Start("web", StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitLog(t, s, "web", upLine)
	stopped := make(chan struct{})
	go func() { _ = s.Stop("web"); close(stopped) }()
	waitStatus(t, s, "web", api.Stopping)
	s.Shutdown(nil)
	<-stopped
	data, _ := os.ReadFile(ints)
	if n := strings.Count(string(data), "int"); n != 1 {
		t.Fatalf("the server got %d interrupts", n)
	}
}

// Shutdown while a Stop is still ending a server's group, whose leader has
// exited but whose child ignores every signal until SIGKILL, waits for that
// Stop to end the group.
func TestShutdownWaitsForAStoppingGroup(t *testing.T) {
	s, pgid, stopped := stoppingGroup(t)
	s.Shutdown(nil)
	if syscall.Kill(-pgid, 0) == nil {
		t.Error("Shutdown returned while the group was still alive")
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	}
	<-stopped
}

// stoppingGroup starts web as a server whose leader exits on Ctrl-C while
// its child ignores every signal until SIGKILL, stops it, and returns the
// group once the leader has exited and the Stop is still ending the child.
func stoppingGroup(t *testing.T) (s *Supervisor, pgid int, stopped chan struct{}) {
	t.Helper()
	s, _ = slowStopSupervisor(t)
	editWeb(s, func(sv *config.Server) {
		sv.Cmd = leaderBye + `(trap '' INT HUP TERM; while :; do sleep 0.1; done) & echo up; while :; do sleep 0.1; done`
	})
	if err := s.Start("web", StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitLog(t, s, "web", upLine)
	pgid = s.Snapshot(19000)[0].PID
	stopped = make(chan struct{})
	go func() { _ = s.Stop("web"); close(stopped) }()
	waitLog(t, s, "web", byeLine)
	if syscall.Kill(-pgid, 0) != nil {
		t.Fatal("the group ended with its leader; nothing to wait for")
	}
	return s, pgid, stopped
}

// A second Stop after the leader exited returns only once the first Stop has
// ended the group.
func TestSecondStopWaitsForTheGroup(t *testing.T) {
	s, pgid, stopped := stoppingGroup(t)
	if err := s.Stop("web"); err != nil {
		t.Fatal(err)
	}
	if syscall.Kill(-pgid, 0) == nil {
		t.Error("the second Stop returned while the group was still alive")
	}
	<-stopped
}

// Removing a server from the config while its group is being ended does not
// let Shutdown forget that group. Apply returns once the
// config applies; the removed server stays listed, removed, until its group
// is gone.
func TestRemovedServerStillEndsBeforeShutdown(t *testing.T) {
	s, pgid, stopped := stoppingGroup(t)
	s.Apply(&config.Config{Shell: "sh", Port: 19000})
	if v := viewOf(s, "web"); !v.Removed {
		t.Fatalf("web after the config dropped it while its group ends: %+v", v)
	}
	s.Shutdown(nil)
	if syscall.Kill(-pgid, 0) == nil {
		t.Error("Shutdown returned while the removed server's group was still alive")
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
	}
	<-stopped
}

// A state file that cannot be written is reported, so the user learns that
// a stop may not survive a daemon crash: the Stop itself fails, and the
// report clears once a write works again. A Start is busy until the run the
// Stop ended is released, which needs that write.
func TestStateSaveErrorIsReported(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}
	s := lifecycleSupervisor(t, "sleep 60", config.RestartNo)
	dir := filepath.Dir(s.state)
	if err := s.Start("web", StartOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if err := s.Stop("web"); err == nil {
		t.Fatal("Stop without a saved state succeeded")
	}
	if s.SaveError() == "" {
		t.Fatal("no save error reported for a read-only state directory")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	startOnceNotBusy(t, s, "web")
	if err := s.SaveError(); err != "" {
		t.Errorf("save error after a write worked again: %s", err)
	}
}

// A server renamed while a Stop ends its group: the config that renames it
// applies at once, and a start of the new name is answered busy until that
// group is gone.
func TestRenamedServerWaitsForItsStoppingGroup(t *testing.T) {
	s, pgid, stopped := stoppingGroup(t)
	cfg := *s.Config()
	sv := s.recFor("web").cfg
	sv.Name = "renamed"
	cfg.Servers = []config.Server{sv}
	s.Apply(&cfg)
	if err := s.Start("renamed", StartOptions{}); !errors.Is(err, ErrBusy) {
		t.Fatalf("a start of the renamed server while its old group ends returned %v, want busy", err)
	}
	<-stopped
	if syscall.Kill(-pgid, 0) == nil {
		t.Fatal("the Stop answered while the old group was still alive")
	}
	if err := s.Start("renamed", untilReady(15*time.Second)); err != nil {
		t.Fatal(err)
	}
}

// A state file of another format is not read: it is kept as
// state.json.unreadable and reported, nothing it lists is restored, and
// state.json stays until the first save replaces it.
func TestUnreadableStateIsKeptAndNotRestored(t *testing.T) {
	state := stateDir(t)
	old := []byte(`{"running": ["web"], "servers": {"web": {"status": "running"}}}`)
	if err := os.WriteFile(statePath(state), old, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Shell: "sh", Port: 19000, Restore: true, Servers: []config.Server{{Name: "web", Cmd: "sleep 60", Dir: t.TempDir(), Enabled: true, Restart: config.RestartNo, Stop: time.Second}}}
	s := testSupervisor(t, cfg, state)
	if got, err := os.ReadFile(unreadablePath(statePath(state))); err != nil || !bytes.Equal(got, old) {
		t.Fatalf("state.json.unreadable = %q, %v; want the old file", got, err)
	}
	if got, _ := os.ReadFile(statePath(state)); !bytes.Equal(got, old) {
		t.Fatal("state.json changed before the first save")
	}
	if msg := s.UnreadableState(); !strings.Contains(msg, "format 0") {
		t.Fatalf("UnreadableState = %q, want the format named", msg)
	}
	s.Recover()
	if v := viewOf(s, "web"); v.Wanted || api.Status(v.Status) == api.Running {
		t.Fatalf("restored from an unreadable state: %+v", v)
	}
	waitFor(t, "the fresh state file", func() bool { _, _, err := readStateFile(statePath(state)); return err == nil })
	if st := readState(t, s); st.Format != stateFormat {
		t.Fatalf("saved format %d, want %d", st.Format, stateFormat)
	}
}

func readState(t *testing.T, s *Supervisor) persisted {
	t.Helper()
	st, _, err := readStateFile(s.state)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// After Shutdown the state still lists the servers to restore; a server
// that crashed just before is saved with its restart due, which the next
// daemon starts at once, and no countdown in its note.
func TestShutdownSavesTheServersToRestore(t *testing.T) {
	cfg := &config.Config{Shell: "sh", Port: 19000, Servers: []config.Server{
		{Name: "web", Cmd: "sleep 60", Dir: t.TempDir(), Enabled: true, Restart: config.RestartNo, Stop: time.Second},
		{Name: "api", Cmd: "exit 3", Dir: t.TempDir(), Enabled: true, Restart: config.RestartOnFailure, Stop: time.Second},
	}}
	s := testSupervisor(t, cfg, stateDir(t))
	if err := s.Start("web", StartOptions{}); err != nil {
		t.Fatal(err)
	}
	// A start whose run crashes may wait for the restarts that follow: the
	// shutdown answers it.
	go func() { _ = s.Start("api", StartOptions{}) }()
	waitFor(t, "api's restart to be due", func() bool { return viewOf(s, "api").RestartPending })
	s.Shutdown(nil)
	st := readState(t, s)
	if len(st.Running) != 2 {
		t.Fatalf("after shutdown: running %v", st.Running)
	}
	if api := serverNamed(st, "api"); strings.Contains(api.Note, "restart") || !api.Restart {
		t.Fatalf("api saved with note %q, restart due %v; want a due restart without a countdown", api.Note, api.Restart)
	}
}

// An automatic restart still waiting for its backoff when the daemon
// crashes happens in the next daemon, which starts it at once, with the
// restarts its round already used.
func TestPendingRestartSurvivesADaemonCrash(t *testing.T) {
	cfg := &config.Config{Shell: "sh", Port: 19000, Restore: true, Servers: []config.Server{{Name: "web", Cmd: "exit 3", Dir: t.TempDir(), Enabled: true, Restart: config.RestartOnFailure, Stop: time.Second}}}
	state := stateDir(t)
	before := testSupervisor(t, cfg, state)
	// A start whose run crashes may wait for the restarts that follow: the
	// shutdown answers it.
	go func() { _ = before.Start("web", StartOptions{}) }()
	// The state as the crashed daemon left it: Shutdown would write it again.
	var data []byte
	waitFor(t, "a pending restart in the state file", func() bool {
		var st persisted
		var err error
		st, data, err = readStateFile(statePath(state))
		return err == nil && serverNamed(st, "web").Restart
	})
	before.Shutdown(nil)
	next := stateDir(t)
	if err := os.WriteFile(statePath(next), data, 0o600); err != nil {
		t.Fatal(err)
	}

	after := testSupervisor(t, cfg, next)
	after.Recover()
	// The restart happens and its crash continues the round.
	waitFor(t, "the pending restart", func() bool { return viewOf(after, "web").Restarts >= 2 })
}

// A Stop whose caller's deadline passes while the host publishes the
// snapshot of its answer reports that answer, not a plain timeout.
func TestStopUnansweredReportsTheAnswerBeingSent(t *testing.T) {
	s := testSupervisor(t, &config.Config{Port: 31999, Servers: []config.Server{{Name: "web", Dir: t.TempDir(), Cmd: "true", Port: 31001, Enabled: true}}}, stateDir(t))
	ch := make(chan loop.Outcome, 1)
	go func() {
		time.Sleep(50 * time.Millisecond)
		ch <- loop.Outcome{Kind: loop.NotStopped, Err: "it was still running; its intent could not be saved"}
	}()
	err := s.stopUnanswered(ch)
	if err == nil || !strings.Contains(err.Error(), "could not be saved") {
		t.Fatalf("the caller's timeout says %v, want the answer that was being sent", err)
	}
}
