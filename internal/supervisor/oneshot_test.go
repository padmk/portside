package supervisor

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/padmk/portside/internal/api"
	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/supervisor/host"
	"github.com/padmk/portside/internal/supervisor/loop"
	"github.com/padmk/portside/internal/supervisor/runview"
)

// taskSupervisor runs the task migrate and the servers api and api2, which
// depend on it. $MARK, $SEEN, $SEEN2 and $RUNS name files in a temporary
// directory, returned as the second value.
func taskSupervisor(t *testing.T, migrate string) (*Supervisor, string) {
	t.Helper()
	return taskSupervisorWith(t, migrate, nil)
}

// taskSupervisorWith is taskSupervisor with edit applied to the task's
// definition first.
func taskSupervisorWith(t *testing.T, migrate string, edit func(*config.Server)) (*Supervisor, string) {
	t.Helper()
	dir := t.TempDir()
	files := t.TempDir()
	env := map[string]string{}
	for _, k := range []string{"MARK", "SEEN", "SEEN2", "RUNS"} {
		env[k] = filepath.Join(files, strings.ToLower(k))
	}
	cfg := &config.Config{Shell: "sh", Port: 19000, Env: env, Servers: []config.Server{
		{Name: "migrate", Cmd: migrate, Dir: dir, Enabled: true, Restart: config.RestartNo, Stop: time.Second, Oneshot: true},
		// Each server copies the task's mark on startup, if it exists by then.
		{Name: "api", Cmd: `cp "$MARK" "$SEEN"; sleep 60`, Dir: dir, Enabled: true, Restart: config.RestartNo, Stop: time.Second, DependsOn: []string{"migrate"}},
		{Name: "api2", Cmd: `cp "$MARK" "$SEEN2"; sleep 60`, Dir: dir, Enabled: true, Restart: config.RestartNo, Stop: time.Second, DependsOn: []string{"migrate"}},
	}}
	if edit != nil {
		edit(&cfg.Servers[0])
	}
	s := testSupervisor(t, cfg, stateDir(t))
	return s, files
}

// A server that depends on a task starts once the task exited with code 0,
// although a server without a port would count as running after 1.5 s.
func TestDependentWaitsForTheTask(t *testing.T) {
	t.Parallel()
	s, files := taskSupervisor(t, `sleep 2; touch "$MARK"`)
	reportCrash(t, s, "migrate")
	if err := s.Start("api", untilReady(10*time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(files, "seen")); err != nil {
		t.Fatal("api started before the task was done")
	}
	v := viewOf(s, "migrate")
	if !v.Oneshot || !v.Done || v.Status != api.Exited || v.Note != "done" || v.Wanted {
		t.Errorf("migrate = %+v", v)
	}
	if h := v.Health(false); h.Expected || !h.Ready {
		t.Errorf("a done task is %+v", h)
	}
	drainOutbox(t, s)
	if streak := hooksOf(s, "migrate").Streak; streak != 0 {
		t.Errorf("success left the crash streak at %d", streak)
	}
}

func assertTaskRuns(t *testing.T, files string, want int) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(files, "runs"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(data), "run\n"); got != want {
		t.Fatalf("the task ran %d times, want %d", got, want)
	}
}

// A dependent started alone or in a batch reports the task's failure
// under its own name. An explicit retry reruns the failed task.
func TestFailedTaskFailsEachDependent(t *testing.T) {
	t.Parallel()
	// Leave a mark so that a dependent started by mistake can copy it.
	s, files := taskSupervisor(t, `touch "$MARK"; echo run >> "$RUNS"; exit 3`)
	// Start numbers that differ from the task's.
	for range 3 {
		_ = s.Stop("api")
		_ = s.Stop("api2")
	}
	names := []string{"migrate", "api", "api2"}
	const taskFailure = "exited with code 3"
	const dependencyFailure = "dependency migrate failed: " + taskFailure
	want := []string{taskFailure, dependencyFailure, dependencyFailure}
	expectFailure := func(name, reason string, err error) {
		t.Helper()
		if _, ok := errors.AsType[*NotReadyError](err); !ok || !strings.HasPrefix(err.Error(), name+": "+reason) {
			t.Fatalf("start of %s = %v, want %q", name, err, reason)
		}
		if v := viewOf(s, name); v.Status != api.Crashed || v.PID != 0 {
			t.Errorf("%s = %+v, want crashed", name, v)
		}
	}
	expectFailure("api", dependencyFailure, s.Start("api", untilReady(10*time.Second)))
	assertTaskRuns(t, files, 1)
	for i, res := range s.StartTogether(names, untilReady(10*time.Second)) {
		expectFailure(names[i], want[i], res.Err)
	}
	assertTaskRuns(t, files, 2)
	expectFailure("migrate", taskFailure, s.Start("migrate", untilReady(10*time.Second)))
	assertTaskRuns(t, files, 3)
	for _, mark := range []string{"seen", "seen2"} {
		if _, err := os.Stat(filepath.Join(files, mark)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected no mark %s after the task failed, stat returned %v", mark, err)
		}
	}
}

// Servers started together share one run of the task they depend on, and
// an explicit start or restart of the task runs it again.
func TestStartsShareOneTaskRun(t *testing.T) {
	t.Parallel()
	s, files := taskSupervisor(t, `echo run >> "$RUNS"; touch "$MARK"`)
	names := []string{"migrate", "api", "api2"}
	for i, res := range s.StartTogether(names, untilReady(10*time.Second)) {
		if res.Err != nil {
			t.Errorf("%s: %v", names[i], res.Err)
		}
	}
	assertTaskRuns(t, files, 1)
	if err := s.Start("migrate", untilReady(10*time.Second)); err != nil {
		t.Fatal(err)
	}
	assertTaskRuns(t, files, 2)
	if err := s.Restart("migrate", untilReady(10*time.Second)); err != nil {
		t.Fatal(err)
	}
	assertTaskRuns(t, files, 3)
}

// A task whose directory is missing fails before any run exists, and that
// failure is known: the task's wait and a dependent's wait answer with it
// at once, not at the deadline.
func TestTaskStageFailureAnswersAtOnce(t *testing.T) {
	t.Parallel()
	s, _ := taskSupervisorWith(t, `touch "$MARK"`, func(sv *config.Server) {
		sv.Dir = filepath.Join(t.TempDir(), "missing")
	})
	since := time.Now()
	const deadline = 30 * time.Second
	err := s.Start("migrate", untilReady(deadline))
	if err == nil || !strings.Contains(err.Error(), "directory not found") {
		t.Fatalf("Start(migrate) = %v, want the staging failure", err)
	}
	err = s.Start("api", untilReady(deadline))
	if err == nil || !strings.Contains(err.Error(), "directory not found") {
		t.Fatalf("Start(api) = %v, want the dependency's staging failure", err)
	}
	if waited := time.Since(since); waited > deadline/3 {
		t.Fatalf("the waits took %v, want the failure at once", waited)
	}
}

// A stopped run does not satisfy a server waiting for the task.
func TestStoppedTaskFailsItsWaiters(t *testing.T) {
	t.Parallel()
	s, _ := taskSupervisor(t, `sleep 60`)
	waited := make(chan error, 1)
	go func() { waited <- s.Start("api", untilReady(10*time.Second)) }()
	waitFor(t, "migrate starting", func() bool { return viewOf(s, "migrate").Status == api.Starting })
	time.Sleep(300 * time.Millisecond)
	if err := s.Stop("migrate"); err != nil {
		t.Fatal(err)
	}
	err := <-waited
	if _, ok := errors.AsType[*NotReadyError](err); !ok || !strings.HasPrefix(err.Error(), "api: dependency migrate failed: stopped") {
		t.Fatalf("Start(api) = %v", err)
	}
}

func TestReloadKeepsOrdinaryExitInHooks(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{Shell: "sh", Port: 19000, Servers: []config.Server{
		{Name: "web", Dir: t.TempDir(), Cmd: "exit 0", Enabled: true, Restart: config.RestartNo},
	}}
	s := testSupervisor(t, cfg, stateDir(t))
	next := *cfg
	next.Servers = append([]config.Server(nil), cfg.Servers...)
	next.Servers[0].Oneshot = true
	s.apply(&next)

	reportCrash(t, s, "web")
	s.mu.Lock()
	rec := s.recs["web"]
	run := loop.Run{Def: loopDef(cfg, cfg.Servers[0]), Record: rec.record, Exit: runview.Evidence{Known: true}}
	s.mu.Unlock()
	s.fireEffects(host.Fired{E: runview.FireEffects{Server: "web"}, Run: run, View: loopViewOf(s, "web")})
	drainOutbox(t, s)

	logs, _ := s.Logs("web")
	if log := string(logs.Raw()); !strings.Contains(log, "exited (code 0)") {
		t.Errorf("ordinary exit log = %q", log)
	}
	if streak := hooksOf(s, "web").Streak; streak != 1 {
		t.Errorf("ordinary exit changed the crash streak to %d", streak)
	}
}
