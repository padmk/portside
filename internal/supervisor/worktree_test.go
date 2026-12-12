package supervisor

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/padmk/portside/internal/config"
)

func TestTemporaryName(t *testing.T) {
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
	main, wt := repoWithWorktree(t)
	cfg := worktreeConfig(main)
	state := t.TempDir()
	s := New(cfg, state)

	// The configured server's own checkout, also from a subdirectory.
	for _, dir := range []string{main, filepath.Join(main, "apps")} {
		if got, err := s.ForCheckout("web", dir); err != nil || got != "web" {
			t.Fatalf("own checkout %s: %q, %v", dir, got, err)
		}
	}

	name, err := s.ForCheckout("web", filepath.Join(wt, "apps"))
	if err != nil {
		t.Fatal(err)
	}
	if name != "web--feature-x" {
		t.Fatalf("name = %q", name)
	}
	if again, err := s.ForCheckout("web", wt); err != nil || again != name {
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

	var view *View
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
	second, err := s.ForCheckout("web", other)
	if err != nil {
		t.Fatal(err)
	}
	if sv2, _ := s.Lookup(second); sv2.Port == sv.Port || sv2.Port == 3001 {
		t.Errorf("second port %d collides", sv2.Port)
	}
}

func TestForCheckoutRejectsOtherRepository(t *testing.T) {
	main, _ := repoWithWorktree(t)
	_, unrelated := repoWithWorktree(t)
	s := New(worktreeConfig(main), t.TempDir())
	if _, err := s.ForCheckout("web", unrelated); err == nil || !strings.Contains(err.Error(), "not a worktree of the repository") {
		t.Errorf("unrelated checkout: %v", err)
	}
	if _, err := s.ForCheckout("web", t.TempDir()); err == nil || !strings.Contains(err.Error(), "not a git checkout") {
		t.Errorf("plain directory: %v", err)
	}
	if _, err := s.ForCheckout("nope", main); err == nil {
		t.Error("unknown server accepted")
	}
}

// A directory whose own .git file points into the repository, at its git
// directory or at another worktree's entry, is not a registered worktree
// and runs no copy; the main checkout of a server in a linked worktree does.
func TestForCheckoutRequiresRegisteredWorktree(t *testing.T) {
	main, wt := repoWithWorktree(t)
	s := New(worktreeConfig(main), t.TempDir())
	for _, target := range []string{filepath.Join(main, ".git"), filepath.Join(main, ".git", "worktrees", filepath.Base(wt))} {
		fake := realDir(t.TempDir())
		if err := os.WriteFile(filepath.Join(fake, ".git"), []byte("gitdir: "+target+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if name, err := s.ForCheckout("web", fake); err == nil || !strings.Contains(err.Error(), "not a worktree of the repository") {
			t.Errorf(".git pointing at %s: %q, %v", target, name, err)
		}
	}

	cfg := worktreeConfig(wt)
	s = New(cfg, t.TempDir())
	if name, err := s.ForCheckout("web", main); err != nil || name == "web" {
		t.Errorf("main checkout of a server in a linked worktree: %q, %v", name, err)
	}
}

// A worktree copy keeps the definition it was created with: a config
// change of its origin leaves it alone. It survives an upgrade in place
// with that definition, and is absent after a cold start of the daemon,
// until the next ensure for the worktree creates it again.
func TestTemporaryServersPersistAndGo(t *testing.T) {
	main, wt := repoWithWorktree(t)
	cfg := worktreeConfig(main)
	state := t.TempDir()
	s := New(cfg, state)
	name, err := s.ForCheckout("web", wt)
	if err != nil {
		t.Fatal(err)
	}
	lookup := func(s *Supervisor) config.Server { sv, _ := s.Lookup(name); return sv }
	frozen := lookup(s)

	// A config reload keeps it and its definition.
	edited := worktreeConfig(main)
	edited.Servers[1].Cmd = "python3 -m http.server {PORT} --bind 127.0.0.1"
	s.Apply(edited)
	if sv, ok := s.Lookup(name); !ok || sv.Cmd != frozen.Cmd || sv.Port != frozen.Port || sv.Dir != frozen.Dir {
		t.Fatalf("after reload: %+v %v, want %+v", sv, ok, frozen)
	}

	// A daemon that took over in place restores it, still as created.
	up := New(edited, state)
	up.Adopt(nil)
	if sv := lookup(up); !up.IsTemporary(name) || sv.Cmd != frozen.Cmd || sv.Port != frozen.Port || sv.Dir != frozen.Dir {
		t.Fatalf("after an upgrade: temporary=%v %+v, want %+v", up.IsTemporary(name), sv, frozen)
	}

	// A cold start does not; the next ensure creates it from the config
	// of then.
	cold := New(edited, state)
	cold.Recover(true)
	if cold.IsTemporary(name) {
		t.Fatal("restored after a cold start")
	}
	if again, err := cold.ForCheckout("web", wt); err != nil || again != name || lookup(cold).Cmd != edited.Servers[1].Cmd {
		t.Fatalf("ensure after a cold start: %q, %v, %+v", again, err, lookup(cold))
	}
	s2 := up

	// Stopping it on request removes it.
	if err := s2.Dismiss(name); err != nil {
		t.Fatal(err)
	}
	if _, ok := s2.Lookup(name); ok {
		t.Error("still present after Dismiss")
	}
	s3 := New(cfg, state)
	s3.Adopt(nil)
	if s3.IsTemporary(name) {
		t.Error("restored after Dismiss")
	}

	// It goes when its origin leaves the config.
	name, _ = s2.ForCheckout("web", wt)
	s2.Apply(&config.Config{Port: 7878, Servers: cfg.Servers[:1]})
	if _, ok := s2.Lookup(name); ok {
		t.Error("kept without its origin")
	}

	// And when its checkout is deleted.
	s2.Apply(cfg)
	name, _ = s2.ForCheckout("web", wt)
	if err := os.RemoveAll(wt); err != nil {
		t.Fatal(err)
	}
	s2.pruneTemporary()
	if _, ok := s2.Lookup(name); ok {
		t.Error("kept after its checkout was deleted")
	}
}
