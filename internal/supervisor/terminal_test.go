package supervisor

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/supervisor/host"
	"github.com/padmk/portside/internal/supervisor/loop"
)

// TestTerminalOfAdoptedRun: after the daemon detaches and a new one adopts
// the run, a terminal opened on it is bound to that run, replays the
// run's earlier output and shows what the run writes for its keystrokes.
func TestTerminalOfAdoptedRun(t *testing.T) {
	t.Parallel()
	state := stateDir(t)
	cfg := &config.Config{Shell: "sh", Port: 19000, Servers: []config.Server{{
		Name: "web", Dir: t.TempDir(), Enabled: true, Restart: config.RestartNo, Stop: time.Second,
		Cmd: `echo before-""detach; while read l; do echo "got:$l"; done`,
	}}}
	first := openAt(cfg, state)
	first.env.Store(os.Environ())
	if err := first.Start("web", StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the first daemon's output", func() bool {
		lb, _ := first.Logs("web")
		return strings.Contains(string(lb.Raw()), "before-detach")
	})
	run := loopViewOf(first, "web").Run
	if _, err := first.h.Ask(soon(), func(w loop.WaiterID) loop.Event { return loop.Shutdown{Waiter: w} }); err != nil {
		t.Fatal(err)
	}
	if err := first.h.Close(soon()); err != nil {
		t.Fatal(err)
	}

	next := testSupervisor(t, cfg, state)
	var term *Terminal
	waitFor(t, "a terminal bound to the adopted run", func() bool {
		if term != nil {
			term.Close()
		}
		var ok bool
		term, ok = next.Terminal("web")
		return ok && term.Run() == run
	})
	defer term.Close()
	backlog, ch := term.Output().Subscribe()
	defer term.Output().Unsubscribe(ch)
	if !strings.Contains(string(backlog), "before-detach") {
		t.Fatalf("the replay lacks the run's earlier output: %q", backlog)
	}
	// Keystrokes are taken once the new daemon holds the run's session.
	waitFor(t, "the keystrokes taken", func() bool { return term.Input([]byte("after\n")) == nil })
	var live strings.Builder
	timeout := time.After(10 * time.Second)
	for !strings.Contains(live.String(), "got:after") {
		select {
		case p := <-ch:
			live.Write(p)
		case <-timeout:
			t.Fatalf("no new output: %q", live.String())
		}
	}
}

// TestDetachDrainsWithoutEnding: output a run wrote just before its daemon
// detached for an update reaches that daemon's stream, which then ends as
// detached, not as the end of the run; the adopting daemon replays all of
// it (well within the replay cap) on a terminal bound to the same run.
func TestDetachDrainsWithoutEnding(t *testing.T) {
	t.Parallel()
	state := stateDir(t)
	cfg := &config.Config{Shell: "sh", Port: 19000, Servers: []config.Server{{
		Name: "web", Dir: t.TempDir(), Enabled: true, Restart: config.RestartNo, Stop: time.Second,
		Cmd: `echo before-""detach; read l; head -c 102400 /dev/zero | tr '\0' x; echo late-""marker; while read l; do echo "got:$l"; done`,
	}}}
	first := openAt(cfg, state)
	first.env.Store(os.Environ())
	if err := first.Start("web", StartOptions{}); err != nil {
		t.Fatal(err)
	}
	run := loopViewOf(first, "web").Run
	var old *Terminal
	waitFor(t, "a terminal bound to the run", func() bool {
		if old != nil {
			old.Close()
		}
		var ok bool
		old, ok = first.Terminal("web")
		return ok && old.Run() == run && strings.Contains(string(old.Output().Raw()), "before-detach")
	})
	defer old.Close()
	waitFor(t, "the keystrokes taken", func() bool { return old.Input([]byte("go\n")) == nil })
	// Detach as soon as the run's output is on disk, before the display
	// has to have read it.
	waitFor(t, "the late output on disk", func() bool { return onDisk(state, "late-marker") })
	if _, err := first.h.Ask(soon(), func(w loop.WaiterID) loop.Event { return loop.Shutdown{Waiter: w} }); err != nil {
		t.Fatal(err)
	}
	if err := first.h.Close(soon()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-old.Ended():
	case <-time.After(10 * time.Second):
		t.Fatal("the detached daemon's stream did not end")
	}
	if old.Why() != host.EndDetached {
		t.Fatalf("the detached daemon's stream ended with %q, want %q", old.Why(), host.EndDetached)
	}
	if !strings.Contains(string(old.Output().Raw()), "late-marker") {
		t.Fatal("the detached daemon's stream lacks output written before the detach")
	}

	next := testSupervisor(t, cfg, state)
	var term *Terminal
	waitFor(t, "a terminal bound to the adopted run", func() bool {
		if term != nil {
			term.Close()
		}
		var ok bool
		term, ok = next.Terminal("web")
		return ok && term.Run() == run
	})
	defer term.Close()
	replay := term.Output().Raw()
	for _, want := range []string{"before-detach", strings.Repeat("x", 102400), "late-marker"} {
		if !bytes.Contains(replay, []byte(want)) {
			t.Fatalf("the adopted run's replay (%d bytes) lacks %.20q", len(replay), want)
		}
	}
	if err := next.Stop("web"); err != nil {
		t.Fatal(err)
	}
}

// onDisk reports whether a file under dir holds s.
func onDisk(dir, s string) bool {
	found := false
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || found {
			return nil //nolint:nilerr // an unreadable entry is not the one looked for
		}
		data, _ := os.ReadFile(p)
		found = bytes.Contains(data, []byte(s))
		return nil
	})
	return found
}

// TestClearLogsClearsTheRunsOutput: after Clear Logs on a running server,
// a terminal opened on its run replays none of the cleared output, and
// shows what the run writes afterwards.
func TestClearLogsClearsTheRunsOutput(t *testing.T) {
	t.Parallel()
	s := lifecycleSupervisor(t, `echo cleared-""output; while read l; do echo "got:$l"; done`, config.RestartNo)
	if err := s.Start("web", StartOptions{}); err != nil {
		t.Fatal(err)
	}
	run := loopViewOf(s, "web").Run
	var term *Terminal
	waitFor(t, "the run's output", func() bool {
		if term != nil {
			term.Close()
		}
		var ok bool
		term, ok = s.Terminal("web")
		return ok && term.Run() == run && strings.Contains(string(term.Output().Raw()), "cleared-output")
	})
	term.Close()
	if err := s.ClearLogs("web"); err != nil {
		t.Fatal(err)
	}
	term, ok := s.Terminal("web")
	if !ok || term.Run() != run {
		t.Fatal("no terminal bound to the run")
	}
	defer term.Close()
	backlog, ch := term.Output().Subscribe()
	defer term.Output().Unsubscribe(ch)
	if strings.Contains(string(backlog), "cleared-output") {
		t.Fatalf("the terminal replays cleared output: %q", backlog)
	}
	waitFor(t, "the keystrokes taken", func() bool { return term.Input([]byte("after\n")) == nil })
	var live strings.Builder
	timeout := time.After(10 * time.Second)
	for !strings.Contains(live.String(), "got:after") {
		select {
		case p := <-ch:
			live.Write(p)
		case <-timeout:
			t.Fatalf("no new output: %q", live.String())
		}
	}
	if err := s.Stop("web"); err != nil {
		t.Fatal(err)
	}
}
