package supervisor

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/padmk/portside/internal/api"
	"github.com/padmk/portside/internal/app"
	"github.com/padmk/portside/internal/config"
)

// fakeClock is a wall clock the test moves.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) set(t time.Time) {
	c.mu.Lock()
	c.t = t
	c.mu.Unlock()
}

// scheduleStart is when the clock of the schedule tests starts.
var scheduleStart = time.Date(2026, 1, 1, 10, 0, 30, 0, time.Local)

func every(t *testing.T, expr string) *config.Schedule {
	t.Helper()
	s, err := config.ParseSchedule(expr)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// scheduleConfig runs job, a task that appends a line to $RUNS, every
// minute; $RUNS is the second value.
func scheduleConfig(t *testing.T) (*config.Config, string) {
	t.Helper()
	runs := filepath.Join(t.TempDir(), "runs")
	cfg := &config.Config{Shell: "sh", Port: 19000, Env: map[string]string{"RUNS": runs}, Servers: []config.Server{
		{Name: "job", Cmd: `echo run >> "$RUNS"`, Dir: t.TempDir(), Enabled: true, Restart: config.RestartNo, Stop: time.Second, Oneshot: true, Schedule: every(t, "* * * * *")},
	}}
	return cfg, runs
}

func scheduleSupervisor(t *testing.T, cfg *config.Config, state string, clock *fakeClock) *Supervisor {
	t.Helper()
	s := newWithClock(cfg, state, clock.now, ReadInventory(state))
	s.env.Store(os.Environ())
	t.Cleanup(func() { s.Shutdown(nil) })
	return s
}

func runCount(t *testing.T, runs string) int {
	t.Helper()
	data, err := os.ReadFile(runs)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(data), "run\n")
}

func scheduleTimes(s *Supervisor, name string) (next, last time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, _ := s.snapViewLocked(name)
	return clockOf(v.Schedule.Next), clockOf(v.Schedule.Last)
}

// waitStatusOf waits until name's status is want.
func waitStatusOf(t *testing.T, s *Supervisor, name string, want api.Status) {
	t.Helper()
	waitFor(t, name+" "+string(want), func() bool { return viewOf(s, name).Status == want })
}

// A due run starts the server with the trigger schedule, which on_crash
// reports for a scheduled task that failed.
func TestScheduledRunStarts(t *testing.T) {
	t.Parallel()
	cfg, runs := scheduleConfig(t)
	out := filepath.Join(t.TempDir(), "calls")
	cfg.Servers[0].Cmd = `echo run >> "$RUNS"; exit 3`
	cfg.Servers[0].OnCrash = fmt.Sprintf(`echo "$%s" >> %s`, app.Env("TRIGGER"), out)
	clock := &fakeClock{t: scheduleStart}
	s := scheduleSupervisor(t, cfg, stateDir(t), clock)

	s.checkSchedules()
	drainOutbox(t, s)
	if n := runCount(t, runs); n != 0 {
		t.Fatalf("a new schedule ran at once (%d runs)", n)
	}
	due := time.Date(2026, 1, 1, 10, 1, 4, 0, time.Local)
	clock.set(due)
	s.checkSchedules()
	drainOutbox(t, s)
	waitStatusOf(t, s, "job", api.Crashed)
	if n := runCount(t, runs); n != 1 {
		t.Fatalf("%d runs, want 1", n)
	}
	if calls := hookCalls(t, out, 5*time.Second); len(calls) != 1 || calls[0] != triggerSchedule {
		t.Errorf("on_crash calls = %q", calls)
	}
	next, last := scheduleTimes(s, "job")
	if !last.Equal(due) || !next.Equal(time.Date(2026, 1, 1, 10, 2, 0, 0, time.Local)) {
		t.Errorf("last %s, next %s", last, next)
	}
	v := viewOf(s, "job")
	if v.Schedule != "* * * * *" || v.NextRun == nil || !v.NextRun.Equal(next) || v.LastRun == nil || !v.LastRun.Equal(due) {
		t.Errorf("view = %+v", v)
	}
}

// A run due while the server runs is skipped and noted in its log.
func TestScheduledRunSkippedWhileRunning(t *testing.T) {
	t.Parallel()
	cfg, _ := scheduleConfig(t)
	cfg.Servers[0].Oneshot = false
	cfg.Servers[0].Cmd = "sleep 60"
	clock := &fakeClock{t: scheduleStart}
	s := scheduleSupervisor(t, cfg, stateDir(t), clock)
	if err := s.Start("job", StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitStatusOf(t, s, "job", api.Running)
	pid := viewOf(s, "job").PID

	clock.set(time.Date(2026, 1, 1, 10, 1, 4, 0, time.Local))
	s.checkSchedules()
	drainOutbox(t, s)
	waitOutput(t, s, "job", "scheduled run skipped: running")
	time.Sleep(300 * time.Millisecond)
	if v := viewOf(s, "job"); v.PID != pid || v.Status != api.Running {
		t.Error("the skipped run started the server again")
	}
	if next, last := scheduleTimes(s, "job"); !last.IsZero() || !next.Equal(time.Date(2026, 1, 1, 10, 2, 0, 0, time.Local)) {
		t.Errorf("last %s, next %s", last, next)
	}
}

// Schedules are future-only: firings missed during a gap (sleep, or a
// daemon that was not running) are skipped, not made up for, and the next
// run is computed from then.
func TestScheduleSkipsMissedFirings(t *testing.T) {
	t.Parallel()
	cfg, runs := scheduleConfig(t)
	clock := &fakeClock{t: scheduleStart}
	s := scheduleSupervisor(t, cfg, stateDir(t), clock)
	s.checkSchedules()
	drainOutbox(t, s)

	woke := time.Date(2026, 1, 1, 13, 30, 10, 0, time.Local)
	clock.set(woke)
	s.checkSchedules()
	drainOutbox(t, s)
	waitOutput(t, s, "job", "scheduled run missed")
	time.Sleep(300 * time.Millisecond)
	s.checkSchedules()
	drainOutbox(t, s)
	if n := runCount(t, runs); n != 0 {
		t.Fatalf("%d runs after the gap, want none", n)
	}
	if v := viewOf(s, "job"); v.Status != api.Stopped || v.LastRun != nil {
		t.Errorf("view = %+v", v)
	}
	if next, _ := scheduleTimes(s, "job"); !next.Equal(time.Date(2026, 1, 1, 13, 31, 0, 0, time.Local)) {
		t.Errorf("next %s", next)
	}
}

// A firing skips a task whose run is still under way.
func TestScheduledRunSkippedWhileTaskRuns(t *testing.T) {
	t.Parallel()
	cfg, runs := scheduleConfig(t)
	cfg.Servers[0].Cmd = `echo run >> "$RUNS"; sleep 60`
	clock := &fakeClock{t: scheduleStart}
	s := scheduleSupervisor(t, cfg, stateDir(t), clock)
	if err := s.Start("job", StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the task runs", func() bool { return runCount(t, runs) == 1 })
	clock.set(time.Date(2026, 1, 1, 10, 1, 4, 0, time.Local))
	s.checkSchedules()
	drainOutbox(t, s)
	waitOutput(t, s, "job", "scheduled run skipped: starting")
	time.Sleep(300 * time.Millisecond)
	if n := runCount(t, runs); n != 1 {
		t.Fatalf("%d runs, want 1", n)
	}
}

// The next and latest run survive a daemon restart: a run is not repeated,
// and one whose time passed while no daemon ran is skipped, however
// recently.
func TestScheduleSurvivesRestart(t *testing.T) {
	t.Parallel()
	cfg, runs := scheduleConfig(t)
	state := stateDir(t)
	due := time.Date(2026, 1, 1, 10, 1, 4, 0, time.Local)
	clock := &fakeClock{t: scheduleStart}
	first := scheduleSupervisor(t, cfg, state, clock)
	first.checkSchedules()
	drainOutbox(t, first)
	clock.set(due)
	first.checkSchedules()
	drainOutbox(t, first)
	waitStatusOf(t, first, "job", api.Exited)
	next, last := scheduleTimes(first, "job")
	first.Shutdown(nil)

	second := scheduleSupervisor(t, cfg, state, clock)
	second.Recover()
	if n, l := scheduleTimes(second, "job"); !n.Equal(next) || !l.Equal(last) {
		t.Fatalf("restored next %s, last %s; want %s, %s", n, l, next, last)
	}
	second.checkSchedules()
	drainOutbox(t, second)
	if n := runCount(t, runs); n != 1 {
		t.Fatalf("%d runs after the restart, want 1", n)
	}
	second.Shutdown(nil)

	// A cold start finds the 10:02 run 4 s late: it passed while no daemon
	// ran, so it is skipped.
	clock.set(time.Date(2026, 1, 1, 10, 2, 4, 0, time.Local))
	third := scheduleSupervisor(t, cfg, state, clock)
	third.Recover()
	third.checkSchedules()
	drainOutbox(t, third)
	waitOutput(t, third, "job", "scheduled run missed")
	time.Sleep(300 * time.Millisecond)
	if n := runCount(t, runs); n != 1 {
		t.Fatalf("%d runs after a cold start 4 s after a run was due, want 1", n)
	}
	third.Shutdown(nil)
}

// A schedule added to the config, or changed, counts from then on.
func TestNewScheduleDoesNotRunAtOnce(t *testing.T) {
	t.Parallel()
	cfg, runs := scheduleConfig(t)
	cfg.Servers[0].Schedule = nil
	clock := &fakeClock{t: scheduleStart}
	s := scheduleSupervisor(t, cfg, stateDir(t), clock)

	clock.set(time.Date(2026, 1, 1, 10, 0, 59, 0, time.Local))
	added, _ := scheduleConfig(t)
	added.Env = cfg.Env
	added.Servers[0].Schedule = every(t, "0 12 * * *")
	s.apply(added)
	s.checkSchedules()
	drainOutbox(t, s)
	if next, _ := scheduleTimes(s, "job"); !next.Equal(time.Date(2026, 1, 1, 12, 0, 0, 0, time.Local)) {
		t.Fatalf("next %s", next)
	}

	clock.set(time.Date(2026, 1, 1, 12, 30, 0, 0, time.Local))
	changed, _ := scheduleConfig(t)
	changed.Env = cfg.Env
	changed.Servers[0].Schedule = every(t, "15 * * * *")
	s.apply(changed)
	s.checkSchedules()
	drainOutbox(t, s)
	if n := runCount(t, runs); n != 0 {
		t.Fatalf("%d runs, want none", n)
	}
	if next, _ := scheduleTimes(s, "job"); !next.Equal(time.Date(2026, 1, 1, 13, 15, 0, 0, time.Local)) {
		t.Errorf("next after the change %s", next)
	}
}

// enabled = false pauses the schedule.
func TestDisabledScheduleDoesNotRun(t *testing.T) {
	t.Parallel()
	cfg, runs := scheduleConfig(t)
	cfg.Servers[0].Enabled = false
	clock := &fakeClock{t: scheduleStart}
	s := scheduleSupervisor(t, cfg, stateDir(t), clock)
	clock.set(time.Date(2026, 1, 1, 10, 1, 4, 0, time.Local))
	s.checkSchedules()
	drainOutbox(t, s)
	time.Sleep(300 * time.Millisecond)
	if n := runCount(t, runs); n != 0 {
		t.Fatalf("%d runs of a disabled server", n)
	}
	if v := viewOf(s, "job"); v.Status != api.Stopped || v.NextRun != nil || v.LastRun != nil {
		t.Errorf("view = %+v", v)
	}
}

// A temporary copy of a scheduled server never starts from the schedule.
func TestTemporaryCopyIgnoresSchedule(t *testing.T) {
	t.Parallel()
	cfg, runs := scheduleConfig(t)
	clock := &fakeClock{t: scheduleStart}
	s := scheduleSupervisor(t, cfg, stateDir(t), clock)
	copyName, err := s.addTemporary(cfg.Servers[0], t.TempDir(), ".", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	s.checkSchedules()
	drainOutbox(t, s)

	clock.set(time.Date(2026, 1, 1, 10, 1, 4, 0, time.Local))
	s.checkSchedules()
	drainOutbox(t, s)
	waitStatusOf(t, s, "job", api.Exited)
	if n := runCount(t, runs); n != 1 {
		t.Fatalf("%d runs, want 1 (the configured server's)", n)
	}
	next, _ := scheduleTimes(s, copyName)
	if v := viewOf(s, copyName); v.Status != api.Stopped || v.Wanted || !next.IsZero() {
		t.Errorf("temporary copy: %s, want %v, next %s", v.Status, v.Wanted, next)
	}
	if v := viewOf(s, copyName); v.Schedule != "" || v.NextRun != nil {
		t.Errorf("temporary view = %+v", v)
	}
}
