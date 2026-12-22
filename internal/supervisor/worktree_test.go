package supervisor

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/padmk/portside/internal/api"
	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/shellenv"
)

func TestTemporaryName(t *testing.T) {
	t.Parallel()
	none := func(string) bool { return false }
	if got := temporaryName("web", "/x/.claude/worktrees/Agent_A46c", none); got != "web--agent-a46c" {
		t.Errorf("name = %q", got)
	}
	if got := temporaryName("web", "/x/.t3/worktrees/proj/0123456789abcdef0123456789", none); got != "web--0123456789abcdef0123" {
		t.Errorf("long label = %q", got)
	}
	taken := func(n string) bool { return n == "web--feature" }
	if got := temporaryName("web", "/x/feature", taken); got != "web--feature-2" {
		t.Errorf("collision = %q", got)
	}
	long := strings.Repeat("a", 60)
	got := temporaryName(long, "/x/feature", none)
	if config.ValidName(got) != nil || len(got) > 63 || !strings.HasSuffix(got, "--feature") {
		t.Errorf("long origin = %q", got)
	}
	if got := temporaryName("web", "/x/___", none); got != "web--worktree" {
		t.Errorf("empty label = %q", got)
	}
}

// repoWithWorktree creates a repository with a commit and a linked worktree
// and returns both top directories (symlinks resolved).
func repoWithWorktree(t *testing.T) (string, string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	base := realDir(t.TempDir())
	main := filepath.Join(base, "main")
	wt := filepath.Join(base, "feature-x")
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if err := os.MkdirAll(filepath.Join(main, "apps", "web"), 0o755); err != nil {
		t.Fatal(err)
	}
	run(base, "init", "-q", main)
	if err := os.WriteFile(filepath.Join(main, "apps", "web", "index.html"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(main, "add", ".")
	run(main, "commit", "-q", "-m", "init")
	run(main, "worktree", "add", "-q", wt)
	return main, wt
}

func worktreeConfig(main string) *config.Config {
	return &config.Config{Port: 7878, Servers: []config.Server{
		{Name: "db", Dir: main, Cmd: "true", Port: 5432, Enabled: true},
		{Name: "web", Dir: filepath.Join(main, "apps", "web"), Cmd: "python3 -m http.server {PORT}", Port: 3001,
			DependsOn: []string{"db"}, Restart: config.RestartOnFailure, Health: "/", Enabled: true},
	}}
}

func TestForCheckoutCreatesTemporaryCopy(t *testing.T) {
	t.Parallel()
	main, wt := repoWithWorktree(t)
	cfg := worktreeConfig(main)
	state := stateDir(t)
	s := testSupervisor(t, cfg, state)

	// The configured server's own checkout, also from a subdirectory.
	for _, dir := range []string{main, filepath.Join(main, "apps")} {
		if got, err := s.ForCheckout("web", dir, time.Now().Add(time.Minute)); err != nil || got != "web" {
			t.Fatalf("own checkout %s: %q, %v", dir, got, err)
		}
	}

	name, err := s.ForCheckout("web", filepath.Join(wt, "apps"), time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if name != "web--feature-x" {
		t.Fatalf("name = %q", name)
	}
	if again, err := s.ForCheckout("web", wt, time.Now().Add(time.Minute)); err != nil || again != name {
		t.Fatalf("second call: %q, %v", again, err)
	}
	sv, ok := s.Lookup(name)
	if !ok {
		t.Fatal("temporary server not found")
	}
	if want := filepath.Join(wt, "apps", "web"); sv.Dir != want {
		t.Errorf("dir = %s, want %s", sv.Dir, want)
	}
	if sv.Port == 0 || sv.Port == 3001 || sv.Port == 5432 || sv.Port == cfg.Port {
		t.Errorf("port = %d", sv.Port)
	}
	if sv.Cmd != cfg.Servers[1].Cmd || sv.Health != "/" || sv.Restart != config.RestartOnFailure || len(sv.DependsOn) != 1 || sv.DependsOn[0] != "db" {
		t.Errorf("definition not copied: %+v", sv)
	}

	var view *api.View
	order := []string{}
	for _, v := range s.Snapshot(7878) {
		order = append(order, v.Name)
		if v.Name == name {
			view = &v
		}
	}
	if view == nil || !view.Temporary || view.Origin != "web" || view.Worktree != wt {
		t.Fatalf("view = %+v", view)
	}
	if strings.Join(order, ",") != "db,web,"+name {
		t.Errorf("order = %v", order)
	}

	// A second copy for another worktree gets another port.
	other := filepath.Join(filepath.Dir(wt), "other")
	cmd := exec.Command("git", "-C", main, "worktree", "add", "-q", other)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("worktree add: %v\n%s", err, out)
	}
	second, err := s.ForCheckout("web", other, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if sv2, _ := s.Lookup(second); sv2.Port == sv.Port || sv2.Port == 3001 {
		t.Errorf("second port %d collides", sv2.Port)
	}
}

func TestForCheckoutRejectsOtherRepository(t *testing.T) {
	t.Parallel()
	main, _ := repoWithWorktree(t)
	_, unrelated := repoWithWorktree(t)
	s := testSupervisor(t, worktreeConfig(main), stateDir(t))
	if _, err := s.ForCheckout("web", unrelated, time.Now().Add(time.Minute)); err == nil || !strings.Contains(err.Error(), "not a worktree of the repository") {
		t.Errorf("unrelated checkout: %v", err)
	}
	if _, err := s.ForCheckout("web", t.TempDir(), time.Now().Add(time.Minute)); err == nil || !strings.Contains(err.Error(), "not a git checkout") {
		t.Errorf("plain directory: %v", err)
	}
	if _, err := s.ForCheckout("nope", main, time.Now().Add(time.Minute)); err == nil {
		t.Error("unknown server accepted")
	}
}

// A directory whose own .git file points into the repository, at its git
// directory or at another worktree's entry, is not a registered worktree
// and runs no copy; the main checkout of a server in a linked worktree does.
func TestForCheckoutRequiresRegisteredWorktree(t *testing.T) {
	t.Parallel()
	main, wt := repoWithWorktree(t)
	s := testSupervisor(t, worktreeConfig(main), stateDir(t))
	for _, target := range []string{filepath.Join(main, ".git"), filepath.Join(main, ".git", "worktrees", filepath.Base(wt))} {
		fake := realDir(t.TempDir())
		if err := os.WriteFile(filepath.Join(fake, ".git"), []byte("gitdir: "+target+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if name, err := s.ForCheckout("web", fake, time.Now().Add(time.Minute)); err == nil || !strings.Contains(err.Error(), "not a worktree of the repository") {
			t.Errorf(".git pointing at %s: %q, %v", target, name, err)
		}
	}

	cfg := worktreeConfig(wt)
	s = testSupervisor(t, cfg, stateDir(t))
	if name, err := s.ForCheckout("web", main, time.Now().Add(time.Minute)); err != nil || name == "web" {
		t.Errorf("main checkout of a server in a linked worktree: %q, %v", name, err)
	}
}

// A linked worktree whose links are relative, as git worktree add
// --relative-paths writes them, runs a copy; a directory whose own .git
// file points at that worktree's entry still does not.
func TestForCheckoutAcceptsRelativeWorktreeLinks(t *testing.T) {
	t.Parallel()
	main, wt := repoWithWorktree(t)
	entry := filepath.Join(main, ".git", "worktrees", filepath.Base(wt))
	relLink, err := filepath.Rel(entry, filepath.Join(wt, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	relEntry, err := filepath.Rel(wt, entry)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(entry, "gitdir"), []byte(relLink+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: "+relEntry+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := testSupervisor(t, worktreeConfig(main), stateDir(t))
	if name, err := s.ForCheckout("web", wt, time.Now().Add(time.Minute)); err != nil || name == "web" {
		t.Errorf("worktree with relative links: %q, %v", name, err)
	}
	fake := realDir(t.TempDir())
	relFake, err := filepath.Rel(fake, entry)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fake, ".git"), []byte("gitdir: "+relFake+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if name, err := s.ForCheckout("web", fake, time.Now().Add(time.Minute)); err == nil || !strings.Contains(err.Error(), "not a worktree of the repository") {
		t.Errorf(".git pointing at the entry relatively: %q, %v", name, err)
	}
}

// A worktree copy keeps the definition it was created with: a config
// change of its origin leaves it alone. It is absent after a cold start of
// the daemon, until the next ensure for the worktree creates it again.
func TestTemporaryServersPersistAndGo(t *testing.T) {
	t.Parallel()
	main, wt := repoWithWorktree(t)
	cfg := worktreeConfig(main)
	state := stateDir(t)
	s := testSupervisor(t, cfg, state)
	name, err := s.ForCheckout("web", wt, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	lookup := func(s *Supervisor) config.Server { sv, _ := s.Lookup(name); return sv }
	frozen := lookup(s)

	// A config reload keeps it and its definition.
	edited := worktreeConfig(main)
	edited.Servers[1].Cmd = "python3 -m http.server {PORT} --bind 127.0.0.1"
	s.apply(edited)
	if sv, ok := s.Lookup(name); !ok || sv.Cmd != frozen.Cmd || sv.Port != frozen.Port || sv.Dir != frozen.Dir {
		t.Fatalf("after reload: %+v %v, want %+v", sv, ok, frozen)
	}

	// A cold start (another boot) does not; the next ensure creates it
	// from the config of then.
	cold := testSupervisor(t, edited, afterReboot(t, state))
	cold.Recover()
	if cold.IsTemporary(name) {
		t.Fatal("restored after a cold start")
	}
	if again, err := cold.ForCheckout("web", wt, time.Now().Add(time.Minute)); err != nil || again != name || lookup(cold).Cmd != edited.Servers[1].Cmd {
		t.Fatalf("ensure after a cold start: %q, %v, %+v", again, err, lookup(cold))
	}
	s2 := s

	// Stopping it on request removes it.
	if err := s2.Dismiss(name); err != nil {
		t.Fatal(err)
	}
	if _, ok := s2.Lookup(name); ok {
		t.Error("still present after Dismiss")
	}

	// It goes when its origin leaves the config.
	name, _ = s2.ForCheckout("web", wt, time.Now().Add(time.Minute))
	s2.apply(&config.Config{Port: 7878, Servers: cfg.Servers[:1]})
	if _, ok := s2.Lookup(name); ok {
		t.Error("kept without its origin")
	}

	// And when its checkout is deleted.
	s2.apply(cfg)
	name, _ = s2.ForCheckout("web", wt, time.Now().Add(time.Minute))
	if err := os.RemoveAll(wt); err != nil {
		t.Fatal(err)
	}
	s2.pruneTemporary()
	if _, ok := s2.Lookup(name); ok {
		t.Error("kept after its checkout was deleted")
	}
}

// Pruning copies whose checkouts are gone dismisses one at a time; a copy
// the config replaces by a configured server of its name meanwhile is not
// pruned: the configured server keeps running.
func TestPruneKeepsReplacementServer(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{Shell: "sh", Port: 19000, Servers: []config.Server{{
		Name: "web", Dir: t.TempDir(), Enabled: true, Restart: config.RestartNo, Stop: 5 * time.Second,
		Cmd: `trap 'sleep 1; exit 0' INT; echo up; while :; do sleep 0.1; done`,
	}}}
	s := testSupervisor(t, cfg, stateDir(t))
	var names []string
	for _, label := range []string{"a", "b"} {
		dir := filepath.Join(t.TempDir(), label)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		name, err := s.addTemporary(cfg.Servers[0], dir, ".", time.Now().Add(time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Start(name, StartOptions{}); err != nil {
			t.Fatal(err)
		}
		waitLog(t, s, name, upLine)
		if err := os.Remove(dir); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	done := make(chan struct{})
	go func() {
		s.pruneTemporary()
		close(done)
	}()
	defer receiveWithin(t, done)
	var first, next string
	waitFor(t, "the first dismissal", func() bool {
		for i, name := range names {
			if viewOf(s, name).Status == api.Stopping {
				first, next = name, names[1-i]
				return true
			}
		}
		return false
	})
	newDef := cfg.Servers[0]
	newDef.Name = next
	newDef.Cmd = "sleep 60"
	s.apply(&config.Config{Shell: "sh", Port: 19000, Servers: []config.Server{cfg.Servers[0], newDef}})
	startOnceNotBusy(t, s, next)
	waitFor(t, "the replacement running", func() bool {
		return !s.IsTemporary(next) && viewOf(s, next).Status == api.Running
	})
	receiveWithin(t, done)
	waitFor(t, first+" gone", func() bool { _, ok := s.Logs(first); return !ok })
	if v := viewOf(s, next); v.Status != api.Running {
		t.Errorf("prune stopped replacement %s, status %s", next, v.Status)
	}
}

// A temporary copy keeps its frozen definition, but its launch reads the
// global settings: a reload that changes them while the copy's spec is
// being built builds it again, and the copy starts with the new ones.
func TestReloadDuringACopysSpecRebuildsItForTheGlobalSettings(t *testing.T) {
	cfg := &config.Config{Shell: "sh", Port: 19000, Servers: []config.Server{{Name: "web", Cmd: "sleep 60", Dir: t.TempDir(), Port: freePort(t), Enabled: true, Stop: time.Second}}}
	s := testSupervisor(t, cfg, stateDir(t))
	name, err := s.addTemporary(cfg.Servers[0], t.TempDir(), ".", time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	var specs atomic.Int32
	entered, release := make(chan struct{}, 1), make(chan struct{})
	s.SetPortRelease(func(ctx context.Context, _ int) {
		if specs.Add(1) > 1 {
			return
		}
		entered <- struct{}{}
		<-release
	})
	started := make(chan error, 1)
	go func() { started <- s.Start(name, StartOptions{}) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("the spec was not built")
	}
	next := *cfg
	next.Shell = "bash"
	applied := make(chan struct{})
	go func() { s.apply(&next); close(applied) }()
	waitFor(t, "the reload to take the config", func() bool { return s.Config().Shell == "bash" })
	close(release)
	receiveWithin(t, applied)
	if err := <-started; err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the copy running", func() bool { return viewOf(s, name).PID != 0 })
	if n := specs.Load(); n != 2 {
		t.Fatalf("%d specs, want 2", n)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, _, run, _ := s.liveRunLocked(name)
	if m := s.metaLocked(run); m == nil || m.Shell != "bash" {
		t.Fatalf("the copy launched with %+v", m)
	}
}

// A login shell that is still being read at the deadline ends the call
// there, before anything else is looked up.
func TestForCheckoutGivesUpWhileTheLoginShellIsRead(t *testing.T) {
	s := openAt(&config.Config{Shell: "sh", Port: 7999, Servers: []config.Server{{Name: "web", Dir: t.TempDir(), Cmd: "true"}}}, t.TempDir())
	t.Cleanup(func() { s.Shutdown(nil) })
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	s.env.SetReader(func() (shellenv.ShellRead, []string) {
		<-release
		return shellenv.ShellRead{}, []string{"PATH=/usr/bin:/bin"}
	})
	if _, err := s.ForCheckout("web", t.TempDir(), time.Now().Add(50*time.Millisecond)); !errors.Is(err, errCheckoutDeadline) {
		t.Fatalf("ForCheckout = %v, want its deadline", err)
	}
}

// A directory from a client is not filled in from the daemon's variables,
// whose values the refusal would show.
func TestForCheckoutKeepsTheDaemonsVariables(t *testing.T) {
	t.Setenv("SESSION_TOKEN", "secret-value")
	t.Setenv("SESSION_DIR", "/secret-value")
	s := testSupervisor(t, &config.Config{Shell: "sh", Port: 7999, OwnEnv: true, Servers: []config.Server{{Name: "web", Dir: t.TempDir(), Cmd: "true"}}}, t.TempDir())
	for _, dir := range []string{"$SESSION_TOKEN", "${SESSION_DIR}", "/x/$SESSION_TOKEN", "~/$SESSION_TOKEN"} {
		if _, err := s.ForCheckout("web", dir, time.Now().Add(time.Minute)); err == nil || strings.Contains(err.Error(), "secret-value") {
			t.Errorf("ForCheckout(%s) = %v, want a refusal without the value", dir, err)
		}
	}
}

// scan's tools follow the PATH in the config's env, which servers get.
func TestServersHaveFollowsTheConfiguredPath(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "only-here"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	s := testSupervisor(t, &config.Config{Shell: "sh", Port: 7999, OwnEnv: true, Env: map[string]string{"PATH": dir}}, t.TempDir())
	if !s.ServersHave("only-here") || s.ServersHave("sh") {
		t.Error("ServersHave does not follow the PATH in the config's env")
	}
}
