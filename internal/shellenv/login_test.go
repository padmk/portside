package shellenv

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/padmk/portside/internal/app"
	"github.com/padmk/portside/internal/config"
)

// A daemon started from a coding agent's shell, or by an app that `open`
// started there, carries that session's variables. The login shell is read
// without them, so no server gets them.
func TestLoginShellReadLeavesOutTheStartingSession(t *testing.T) {
	session := map[string]string{
		"NO_COLOR": "1", "PAGER": "cat", "CODEX_CI": "1", "CODEX_THREAD_ID": "t",
		"CLAUDE_CODE_MESSAGING_TOKEN": "secret", "ELECTRON_RUN_AS_NODE": "1",
		"MallocStackLogging": "0", "VIRTUAL_ENV": "/x/.venv", "TERM": "dumb", "LC_ALL": "C.UTF-8",
	}
	for k, v := range session {
		t.Setenv(k, v)
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("LANG", "en_US.UTF-8")
	t.Setenv("SSH_AUTH_SOCK", "/run/agent/listener")
	t.Setenv(app.Env("STATE_DIR"), "/x/state")
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.WriteFile(filepath.Join(home, ".profile"), []byte("export FROM_PROFILE=yes PATH=\"/from/profile:$PATH\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	env, err := readShell("/bin/sh", "/bin/nu")
	if err != nil {
		t.Fatal(err)
	}
	for k := range session {
		if slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, k+"=") }) {
			t.Errorf("%s of the starting session reached the login environment", k)
		}
	}
	path := filepath.SplitList(Lookup(env, "PATH"))
	if slices.Contains(path, dir) {
		t.Errorf("PATH keeps the starting session's %s", dir)
	}
	if !slices.Contains(path, "/from/profile") || !slices.Contains(path, "/usr/bin") {
		t.Errorf("PATH=%v lacks the profile's or the system's directories", path)
	}
	for k, want := range map[string]string{
		"HOME": home, "LANG": "en_US.UTF-8", "SSH_AUTH_SOCK": "/run/agent/listener",
		app.Env("STATE_DIR"): "/x/state", "FROM_PROFILE": "yes", "SHELL": "/bin/nu",
	} {
		if got := Lookup(env, k); got != want {
			t.Errorf("%s=%q, want %q", k, got, want)
		}
	}
}

// A read that fails gives servers no more of the starting session than one
// that works, but the daemon's PATH, so commands are still found.
func TestFailedLoginShellReadLeavesOutTheStartingSession(t *testing.T) {
	t.Setenv("CLAUDE_CODE_MESSAGING_TOKEN", "secret")
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	c := &Cache{}
	c.SetReader(func() (ShellRead, []string) { return ShellRead{Err: "timed out"}, nil })
	env := c.Get(t.Context(), false, nil)
	if Lookup(env, "CLAUDE_CODE_MESSAGING_TOKEN") != "" {
		t.Error("a token of the starting session reached the fallback environment")
	}
	if !slices.Contains(filepath.SplitList(Lookup(env, "PATH")), dir) || Lookup(env, "HOME") == "" {
		t.Errorf("the fallback environment lacks the daemon's PATH or HOME: %v", env)
	}
	if own := c.Get(t.Context(), true, nil); Lookup(own, "CLAUDE_CODE_MESSAGING_TOKEN") != "secret" {
		t.Error("login_env = false no longer gives the daemon's own environment")
	}
}

func TestReadEnvironmentFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "environment")
	if err := os.WriteFile(path, []byte("# comment=1\nPATH=\"/usr/bin:/snap/bin\"\nexport https_proxy='http://proxy:3128'\n\nA=b=c\nbroken\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	want := []string{"PATH=/usr/bin:/snap/bin", "https_proxy=http://proxy:3128", "A=b=c"}
	if got := readEnvironment(path); !slices.Equal(got, want) {
		t.Errorf("read %q, want %q", got, want)
	}
}

func TestWindowsPathUnderWSL(t *testing.T) {
	got := withWindowsPath("/usr/bin:/bin", "/x/.venv/bin:/usr/bin:/mnt/c/Windows:/mnt/c/Windows")
	if want := "/usr/bin:/bin:/mnt/c/Windows"; got != want {
		t.Errorf("PATH=%s, want %s", got, want)
	}
}

// A failed read after one that worked keeps that one.
func TestFailedReadKeepsTheLastGoodOne(t *testing.T) {
	reads := [][]string{{"PATH=/good"}, nil}
	c := &Cache{probed: true}
	c.SetReader(func() (ShellRead, []string) {
		env := reads[0]
		reads = reads[1:]
		return ShellRead{}, env
	})
	for range 2 {
		c.fetched = c.fetched.Add(-2 * shellEnvTTL)
		if got := Lookup(c.Get(t.Context(), false, nil), "PATH"); got != "/good" {
			t.Fatalf("PATH=%s, want /good", got)
		}
	}
}

// scan proposes a tool only when servers find it: one that is on the
// caller's PATH alone, such as in its virtual environment, does not count.
func TestServerPathLeavesOutTheCallersPath(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "only-here"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if p := ExecutableIn("only-here", ServerPath(&config.Config{})); p != "" {
		t.Errorf("found %s on the servers' PATH", p)
	}
	for name, cfg := range map[string]*config.Config{
		"login_env = false": {OwnEnv: true},
		"path":              {PathPrepend: []string{dir}},
		"PATH in env":       {Env: map[string]string{"PATH": dir}},
	} {
		if ExecutableIn("only-here", ServerPath(cfg)) == "" {
			t.Errorf("%s does not count", name)
		}
	}
	if p := ServerPath(&config.Config{OwnEnv: true, Env: map[string]string{"PATH": "/x"}}); p != "/x" {
		t.Errorf("PATH=%s with one in the config's env, want /x as servers get it", p)
	}
}

// Only a daemon that systemd itself started passes its environment whole: a
// SYSTEMD_EXEC_PID inherited from a desktop's unit names another process.
func TestOnlyADaemonOfSystemdKeepsItsEnvironment(t *testing.T) {
	t.Setenv("SESSION_TOKEN", "secret")
	for pid, want := range map[string]string{
		"":                              "",
		strconv.Itoa(os.Getppid()):      "",
		strconv.Itoa(os.Getpid()):       "secret",
		strconv.Itoa(os.Getpid()) + "0": "",
	} {
		t.Setenv("SYSTEMD_EXEC_PID", pid)
		if got := Lookup(loginEnviron("/bin/sh"), "SESSION_TOKEN"); got != want {
			t.Errorf("with SYSTEMD_EXEC_PID=%q the token is %q, want %q", pid, got, want)
		}
	}
}
