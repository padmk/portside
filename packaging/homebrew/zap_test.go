// Package homebrew holds the tests of the Homebrew templates' scripts.
package homebrew

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// zapScript is the cask's zap script as Homebrew runs it: the squiggly
// heredoc after `args: ["-c", <<~'SH']`, its common indentation removed,
// with the lock wait shortened to wait seconds.
func zapScript(t *testing.T, wait string) string {
	t.Helper()
	data, err := os.ReadFile("portside.rb.tmpl")
	if err != nil {
		t.Fatal(err)
	}
	var body []string
	in := false
	for line := range strings.SplitSeq(string(data), "\n") {
		switch {
		case !in && strings.Contains(line, `args:       ["-c", <<~'SH'],`):
			in = true
		case in && strings.TrimSpace(line) == "SH":
			in = false
		case in:
			body = append(body, line)
		}
	}
	if len(body) == 0 || in {
		t.Fatal("no zap script heredoc in portside.rb.tmpl")
	}
	indent := -1
	for _, l := range body {
		if strings.TrimSpace(l) == "" {
			continue
		}
		if n := len(l) - len(strings.TrimLeft(l, " ")); indent < 0 || n < indent {
			indent = n
		}
	}
	for i, l := range body {
		if len(l) >= indent {
			body[i] = l[indent:]
		}
	}
	script := strings.Join(body, "\n") + "\n"
	if !strings.Contains(script, "-t 60 ") {
		t.Fatal("the zap script's lock wait changed; update this test")
	}
	return strings.Replace(script, "-t 60 ", "-t "+wait+" ", 1)
}

// zapHome is a home directory with the state directory, and its shims
// directory when shims is set.
func zapHome(t *testing.T, shims bool) (home, state string) {
	t.Helper()
	home = t.TempDir()
	state = filepath.Join(home, ".local", "state", "portside")
	dir := state
	if shims {
		dir = filepath.Join(state, "shims")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return home, state
}

// runZap runs the zap script with HOME at home and returns its exit code
// and what it wrote on stderr.
func runZap(t *testing.T, script, home string) (int, string) {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", script)
	cmd.Env = append(os.Environ(), "HOME="+home)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return exit.ExitCode(), stderr.String()
	}
	if err != nil {
		t.Fatal(err)
	}
	return 0, stderr.String()
}

func TestZapScript(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the cask's zap script runs on macOS")
	}
	script := zapScript(t, "1")

	t.Run("no state directory", func(t *testing.T) {
		if code, stderr := runZap(t, script, t.TempDir()); code != 0 {
			t.Fatalf("exit %d: %s", code, stderr)
		}
	})
	t.Run("no run directory", func(t *testing.T) {
		home, state := zapHome(t, true)
		if err := os.MkdirAll(filepath.Join(state, "shims", ".trash-1"), 0o700); err != nil {
			t.Fatal(err)
		}
		if code, stderr := runZap(t, script, home); code != 0 {
			t.Fatalf("exit %d: %s", code, stderr)
		}
	})
	t.Run("a run directory", func(t *testing.T) {
		home, state := zapHome(t, true)
		if err := os.MkdirAll(filepath.Join(state, "shims", "r1"), 0o700); err != nil {
			t.Fatal(err)
		}
		if code, stderr := runZap(t, script, home); code == 0 || !strings.Contains(stderr, "r1") {
			t.Fatalf("exit %d with a run directory left: %q", code, stderr)
		}
	})
	t.Run("an unreadable shims directory", func(t *testing.T) {
		home, state := zapHome(t, true)
		shims := filepath.Join(state, "shims")
		if err := os.MkdirAll(filepath.Join(shims, "r1"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(shims, 0o300); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(shims, 0o700) })
		if code, stderr := runZap(t, script, home); code == 0 || !strings.Contains(stderr, "cannot read") {
			t.Fatalf("exit %d with an unreadable shims directory: %q", code, stderr)
		}
	})
	t.Run("a daemon holds the lock", func(t *testing.T) {
		home, state := zapHome(t, true)
		lock, err := os.OpenFile(filepath.Join(state, "daemon.lock"), os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			t.Fatal(err)
		}
		if code, stderr := runZap(t, script, home); code == 0 || !strings.Contains(stderr, "still runs") {
			t.Fatalf("exit %d while the lock was held: %q", code, stderr)
		}
	})
	// A process that has the lock file open without a lock (a command
	// testing it, say) is neither waited for nor signalled.
	t.Run("a reader of the lock file", func(t *testing.T) {
		home, state := zapHome(t, true)
		lockFile := filepath.Join(state, "daemon.lock")
		if err := os.WriteFile(lockFile, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		reader := exec.Command("/bin/sh", "-c", `exec 3<"$0"; exec sleep 30`, lockFile)
		if err := reader.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = reader.Process.Kill()
			_ = reader.Wait()
		}()
		time.Sleep(200 * time.Millisecond) // the reader has opened the file
		code, stderr := runZap(t, script, home)
		if code != 0 {
			t.Fatalf("exit %d with only a reader of the lock file: %s", code, stderr)
		}
		if err := reader.Process.Signal(syscall.Signal(0)); err != nil {
			t.Fatalf("the reader of the lock file is gone after zap: %v", err)
		}
	})
}
