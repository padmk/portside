package supervisor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/padmk/portside/internal/api"
	"github.com/padmk/portside/internal/config"
)

// fakeMemory makes usage samples report rss bytes for web's process tree
// instead of reading the process table.
func fakeMemory(s *Supervisor) *atomic.Int64 {
	var rss atomic.Int64
	s.processes = func(context.Context) map[int]procSample {
		pid := viewOf(s, "web").PID
		if pid == 0 {
			return nil
		}
		return map[int]procSample{pid: {ppid: 1, rss: rss.Load()}}
	}
	return &rss
}

// memoryStop is a server that takes a second to exit after Ctrl-C and
// records every Ctrl-C it gets in the file named by $INTS; memoryUp is the
// line it prints once its trap is set (the command echoed before its
// output contains "up" too).
const (
	memoryStop = `trap 'echo int >> "$INTS"; sleep 1; exit 0' INT; echo up; while :; do sleep 0.1; done`
	memoryUp   = "\nup\r\n"
)

// memorySupervisor runs memoryStop as web with a 2 GB memory_limit, an
// on_crash command and samples it controls.
func memorySupervisor(t *testing.T, restart string, edit func(*config.Server)) (*Supervisor, *atomic.Int64, string, string) {
	t.Helper()
	return memoryServer(t, memoryStop, restart, edit)
}

// memoryServer is memorySupervisor running script.
func memoryServer(t *testing.T, script, restart string, edit func(*config.Server)) (*Supervisor, *atomic.Int64, string, string) {
	t.Helper()
	ints := filepath.Join(t.TempDir(), "ints")
	s, calls := crashHookSupervisor(t, script, restart, func(sv *config.Server) {
		sv.Env = map[string]string{"INTS": ints}
		sv.MemoryLimit = config.Size{Bytes: 2e9}
		if edit != nil {
			edit(sv)
		}
	})
	return s, fakeMemory(s), calls, ints
}

// waitMemoryStatus waits until web's status is want.
func waitMemoryStatus(t *testing.T, s *Supervisor, want api.Status) {
	t.Helper()
	waitFor(t, "web "+string(want), func() bool { return viewOf(s, "web").Status == want })
}

func sampleUsage(s *Supervisor) { s.check(context.Background(), map[string]int{}, true) }

const memoryNote = "used 2.3 GB, over memory_limit 2 GB"

// A sample over memory_limit stops the server for good (one Ctrl-C for a
// server that exits on it) with a note of the measured usage and the
// limit: the server ends crashed and not wanted, also with exit code 0,
// and on_crash and the desktop notification report it.
func TestMemoryLimitStops(t *testing.T) {
	t.Parallel()
	s, rss, calls, ints := memoryServer(t, `trap 'echo int >> "$INTS"; exit 0' INT; echo up; while :; do sleep 0.1; done`, config.RestartNo, nil)
	notes := make(chan string, 4)
	cfg := *s.Config()
	cfg.Notify = true
	s.apply(&cfg)
	s.mu.Lock()
	s.notifier = func(title, msg string) { notes <- title + ": " + msg }
	s.mu.Unlock()
	if err := s.Start("web", StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitOutput(t, s, "web", memoryUp)
	rss.Store(1.9e9)
	sampleUsage(s)
	if v := viewOf(s, "web"); v.PID == 0 || v.Status == api.Stopping {
		t.Fatalf("stopped under the limit: %+v", v)
	}
	rss.Store(2.3e9)
	sampleUsage(s)
	waitFor(t, "the stop over the limit", func() bool { v := viewOf(s, "web"); return v.Note == memoryNote && !v.Wanted })
	sampleUsage(s) // a second sample during or after the stop sends nothing more
	waitMemoryStatus(t, s, api.Stopped)
	if v := viewOf(s, "web"); v.Note != memoryNote || v.Wanted || v.RestartPending {
		t.Fatalf("after the stop: %+v", v)
	}
	if got := hookCalls(t, calls, 5*time.Second); len(got) != 1 || got[0] != "web|0|0|"+memoryNote {
		t.Fatalf("on_crash calls = %q", got)
	}
	select {
	case n := <-notes:
		if !strings.HasPrefix(n, "web stopped: ") || !strings.Contains(n, memoryNote) {
			t.Errorf("notification %q", n)
		}
	case <-time.After(5 * time.Second):
		t.Error("no notification")
	}
	if data, _ := os.ReadFile(ints); string(data) != "int\n" {
		t.Fatalf("interrupts = %q, want one", data)
	}
	waitOutput(t, s, "web", "stopped: "+memoryNote)
}

// No restart policy restarts a server memory_limit stopped: it stays
// down until a Start, and a changed limit applies at the next sample.
func TestMemoryLimitStaysStopped(t *testing.T) {
	t.Parallel()
	s, rss, calls, _ := memorySupervisor(t, config.RestartAlways, nil)
	if err := s.Start("web", StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitOutput(t, s, "web", memoryUp)
	rss.Store(2.3e9)
	sampleUsage(s)
	waitOutput(t, s, "web", "stopped: "+memoryNote)
	time.Sleep(1500 * time.Millisecond) // longer than the first restart delay
	if v := viewOf(s, "web"); v.Status != api.Stopped || v.PID != 0 || v.Wanted || v.RestartPending || v.Note != memoryNote {
		t.Fatalf("after the stop: %+v", v)
	}
	if got := hookCalls(t, calls, 5*time.Second); len(got) != 1 {
		t.Fatalf("on_crash calls = %q", got)
	}
	editWeb(s, func(sv *config.Server) { sv.MemoryLimit = config.Size{} })
	if err := s.Start("web", StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitMemoryStatus(t, s, api.Running)
	sampleUsage(s)
	if v := viewOf(s, "web"); v.PID == 0 || v.Status == api.Stopping || v.Note != "" {
		t.Fatalf("stopped with the limit removed: %+v", v)
	}
}

// A Stop during a stop for memory_limit sends no second Ctrl-C, and the
// server ends down and not wanted.
func TestStopDuringAMemoryStopSendsOneInterrupt(t *testing.T) {
	t.Parallel()
	s, rss, _, ints := memorySupervisor(t, config.RestartAlways, nil)
	if err := s.Start("web", StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitOutput(t, s, "web", memoryUp)
	rss.Store(2.3e9)
	sampleUsage(s)
	if err := s.Stop("web"); err != nil {
		t.Fatal(err)
	}
	if v := viewOf(s, "web"); v.Wanted || v.PID != 0 || v.RestartPending {
		t.Fatalf("after Stop: %+v", v)
	}
	if data, _ := os.ReadFile(ints); string(data) != "int\n" {
		t.Fatalf("interrupts = %q, want one", data)
	}
}

// A task over its limit is stopped and crashed, not done, although it
// exits with code 0.
func TestMemoryLimitStopsATask(t *testing.T) {
	t.Parallel()
	s, rss, calls, _ := memorySupervisor(t, config.RestartNo, func(sv *config.Server) { sv.Oneshot = true })
	if err := s.Start("web", StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitOutput(t, s, "web", memoryUp)
	rss.Store(2.3e9)
	sampleUsage(s)
	waitMemoryStatus(t, s, api.Stopped)
	if v := viewOf(s, "web"); v.Note != memoryNote || v.Done {
		t.Fatalf("task over its limit: %+v", v)
	}
	// on_crash reports the stop; waited for, so it does not write into
	// the test's directory as that is removed.
	if got := hookCalls(t, calls, 5*time.Second); len(got) != 1 {
		t.Fatalf("on_crash calls = %q", got)
	}
}
