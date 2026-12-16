package supervisor

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/padmk/portside/internal/api"
	"github.com/padmk/portside/internal/app"
	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/ports"
	"github.com/padmk/portside/internal/supervisor/loop"
)

// hookServer is a supervisor that runs script as server web on the real
// system, with edit applied to web's definition first.
func hookServer(t *testing.T, script, restart string, edit func(*config.Server)) *Supervisor {
	t.Helper()
	sv := config.Server{Name: "web", Cmd: script, Dir: t.TempDir(), Enabled: true, Restart: restart, Stop: time.Second}
	if edit != nil {
		edit(&sv)
	}
	cfg := &config.Config{Shell: "sh", Port: 19000, Servers: []config.Server{sv}}
	s := testSupervisor(t, cfg, stateDir(t))
	s.notifier = nil
	return s
}

// crashHookCommand appends what on_crash was told to out, and its log
// tail to out.tail.
func crashHookCommand(out string) string {
	return fmt.Sprintf(`printf '%%s|%%s|%%s|%%s\n' "$%s" "$%s" "$%s" "$%s" >> %s; printf '%%s' "$%s" > %s.tail`,
		app.Env("SERVER"), app.Env("EXIT_CODE"), app.Env("RESTARTS"), app.Env("NOTE"), out, app.Env("LOG_TAIL"), out)
}

// crashHookSupervisor runs script as server web with an on_crash command
// that appends what it was told to a file, returned as the second value.
func crashHookSupervisor(t *testing.T, script, restart string, edit func(*config.Server)) (*Supervisor, string) {
	t.Helper()
	out := filepath.Join(t.TempDir(), "calls")
	s := hookServer(t, script, restart, func(sv *config.Server) {
		sv.OnCrash = crashHookCommand(out)
		if edit != nil {
			edit(sv)
		}
	})
	return s, out
}

// hookCalls waits up to d for at least one call and then a little longer for
// any further ones, and returns them.
func hookCalls(t *testing.T, out string, d time.Duration) []string {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(out); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	time.Sleep(500 * time.Millisecond)
	data, err := os.ReadFile(out)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

// waitOutput waits until a server's scrollback contains want.
func waitOutput(t *testing.T, s *Supervisor, name, want string) {
	t.Helper()
	lb, _ := s.Logs(name)
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(string(lb.Raw()), want) {
		if time.Now().After(deadline) {
			t.Fatalf("%s output lacks %q: %q", name, want, lb.Raw())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestCrashHookOnlyForCrashes(t *testing.T) {
	t.Parallel()
	s, out := crashHookSupervisor(t, "sleep 60", config.RestartNo, nil)
	if err := s.Start("web", StartOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := s.Stop("web"); err != nil {
		t.Fatal(err)
	}
	editWeb(s, func(sv *config.Server) { sv.Cmd = "exit 0" })
	_ = s.Start("web", StartOptions{}) // a run that ends at once may fail its start
	if calls := hookCalls(t, out, 2*time.Second); calls != nil {
		t.Fatalf("a stop or a clean exit ran on_crash: %q", calls)
	}
	editWeb(s, func(sv *config.Server) { sv.Cmd = "exit 7" })
	_ = s.Start("web", StartOptions{})
	if calls := hookCalls(t, out, 5*time.Second); len(calls) != 1 || calls[0] != "web|7|0|exited with code 7" {
		t.Fatalf("calls = %q", calls)
	}
}

func TestCrashHookForFailedStart(t *testing.T) {
	t.Parallel()
	s, out := crashHookSupervisor(t, "sleep 60", config.RestartOnFailure, func(sv *config.Server) {
		sv.Dir = filepath.Join(sv.Dir, "missing")
	})
	if err := s.Start("web", StartOptions{}); err == nil {
		t.Fatal("start in a missing directory succeeded")
	}
	calls := hookCalls(t, out, 5*time.Second)
	if len(calls) != 1 || !strings.HasPrefix(calls[0], "web||0|directory not found") {
		t.Fatalf("calls = %q", calls)
	}
}

func TestCrashHookWhenThePortIsTaken(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	s, out := crashHookSupervisor(t, "sleep 60", config.RestartNo, func(sv *config.Server) {
		sv.Port = ln.Addr().(*net.TCPAddr).Port
	})
	if err := s.Start("web", StartOptions{}); err == nil {
		t.Fatal("start on a taken port succeeded")
	}
	if calls := hookCalls(t, out, 5*time.Second); len(calls) != 1 || !strings.HasPrefix(calls[0], "web||0|port ") {
		t.Fatalf("calls = %q", calls)
	}
}

// A crash command that leaves a process in another process group holding
// its output still finishes, also when it runs past its time limit, so it
// never keeps a slot.
func TestCrashHookBackgroundProcessHoldsOutput(t *testing.T) {
	if _, err := exec.LookPath("perl"); err != nil {
		t.Skip("perl not found")
	}
	old := hookTimeout
	hookTimeout = 500 * time.Millisecond
	t.Cleanup(func() { hookTimeout = old })
	for _, tail := range []string{"exit 0", "sleep 10"} {
		pidFile := filepath.Join(t.TempDir(), "pid")
		// The background process leaves the command's process group and
		// keeps its standard output open.
		command := fmt.Sprintf(`perl -e 'setpgrp(0, 0); sleep 20' & echo $! > %s; %s`, pidFile, tail)
		t.Cleanup(func() {
			if data, err := os.ReadFile(pidFile); err == nil {
				if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && pid > 1 {
					_ = syscall.Kill(-pid, syscall.SIGKILL)
				}
			}
		})
		finished := make(chan struct{})
		go func() {
			runHook("on_crash", command, os.Environ(), "web")
			close(finished)
		}()
		select {
		case <-finished:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: the crash command never finished", tail)
		}
	}
}

// eventCommand appends the event, trigger, streak and what it recovered
// from to out.
func eventCommand(out string) string {
	return fmt.Sprintf(`printf '%%s|%%s|%%s|%%s\n' "$%s" "$%s" "$%s" "$%s" >> %s`,
		app.Env("EVENT"), app.Env("TRIGGER"), app.Env("STREAK"), app.Env("RECOVERED_FROM"), out)
}

// waitCalls waits up to d for n calls in out and returns all of them.
func waitCalls(t *testing.T, out string, n int, d time.Duration) []string {
	t.Helper()
	var calls []string
	for deadline := time.Now().Add(d); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if data, err := os.ReadFile(out); err == nil {
			if calls = strings.Split(strings.TrimSpace(string(data)), "\n"); len(calls) >= n {
				return calls
			}
		}
	}
	t.Fatalf("calls = %q, want %d", calls, n)
	return nil
}

// Failed starts in a row count up until the server is ready, which
// on_recover reports, and a crash after that starts a new streak.
func TestCrashStreakAndRecovery(t *testing.T) {
	t.Parallel()
	out := filepath.Join(t.TempDir(), "events")
	s := hookServer(t, "exit 3", config.RestartNo, func(sv *config.Server) {
		sv.OnCrash, sv.OnRecover, sv.ReadyAfter = eventCommand(out), eventCommand(out), 100*time.Millisecond
	})
	for i := range 2 {
		_ = s.Start("web", StartOptions{}) // a run that ends at once may fail its start
		waitCalls(t, out, i+1, 10*time.Second)
	}
	editWeb(s, func(sv *config.Server) { sv.Cmd = "sleep 60" })
	if err := s.Start("web", StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitCalls(t, out, 3, 10*time.Second)
	if err := s.Stop("web"); err != nil {
		t.Fatal(err)
	}
	editWeb(s, func(sv *config.Server) { sv.Cmd = "exit 3" })
	_ = s.Start("web", StartOptions{})
	calls := waitCalls(t, out, 4, 10*time.Second)
	want := []string{"crashed|start|1|", "crashed|start|2|", "recovered|start||crashed", "crashed|start|1|"}
	if !slices.Equal(calls, want) {
		t.Fatalf("calls = %q, want %q", calls, want)
	}
}

// A running server that stops answering is reported once after
// unready_after, and its recovery once.
func TestUnreadyAndRecoveryReportedOnce(t *testing.T) {
	out := filepath.Join(t.TempDir(), "events")
	s := hookServer(t, listenCmd(t), config.RestartNo, func(sv *config.Server) {
		sv.Port, sv.OnUnready, sv.OnRecover, sv.UnreadyAfter = freePort(t), eventCommand(out), eventCommand(out), 500*time.Millisecond
	})
	if err := s.Start("web", StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "web running", func() bool { return viewOf(s, "web").Status == api.Running })
	pid := viewOf(s, "web").PID
	if err := syscall.Kill(pid, syscall.SIGUSR1); err != nil {
		t.Fatal(err)
	}
	waitCalls(t, out, 1, 10*time.Second)
	time.Sleep(2 * time.Second) // further failed checks report nothing more
	if err := syscall.Kill(pid, syscall.SIGUSR1); err != nil {
		t.Fatal(err)
	}
	waitCalls(t, out, 2, 10*time.Second)
	calls := hookCalls(t, out, 5*time.Second)
	if want := []string{"unready|start||", "recovered|start||unready"}; !slices.Equal(calls, want) {
		t.Fatalf("calls = %q, want %q", calls, want)
	}
}

// umask sets the mode of files the server creates; without it the server
// keeps the daemon's.
func TestServerUmask(t *testing.T) {
	t.Parallel()
	s := hookServer(t, "touch made; sleep 60", config.RestartNo, nil)
	for _, tc := range []struct {
		umask string
		mode  os.FileMode
	}{{"0077", 0o600}, {"027", 0o640}} {
		var file string
		editWeb(s, func(sv *config.Server) {
			sv.Umask = tc.umask
			file = filepath.Join(sv.Dir, "made")
		})
		_ = os.Remove(file)
		if err := s.Start("web", StartOptions{}); err != nil {
			t.Fatal(err)
		}
		var st os.FileInfo
		var err error
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			if st, err = os.Stat(file); err == nil {
				break
			}
		}
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != tc.mode {
			t.Fatalf("umask %s: mode %v, want %v", tc.umask, st.Mode().Perm(), tc.mode)
		}
		if err := s.Stop("web"); err != nil {
			t.Fatal(err)
		}
	}
}

// login_env = false gives servers the daemon's own environment, not the
// login shell's.
func TestOwnEnvironment(t *testing.T) {
	t.Parallel()
	// Written in one rename, so the test never reads a file the shell has
	// created but printf not yet written.
	s := hookServer(t, `printf '%s' "$ONLY_IN_LOGIN_SHELL" > seen.tmp && mv seen.tmp seen; sleep 60`, config.RestartNo, nil)
	s.env.Store(append(os.Environ(), "ONLY_IN_LOGIN_SHELL=yes"))
	file := filepath.Join(s.recFor("web").cfg.Dir, "seen")
	for _, own := range []bool{false, true} {
		cfg := *s.Config()
		cfg.OwnEnv = own
		s.apply(&cfg)
		_ = os.Remove(file)
		if err := s.Start("web", StartOptions{}); err != nil {
			t.Fatal(err)
		}
		var data []byte
		var err error
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			if data, err = os.ReadFile(file); err == nil {
				break
			}
		}
		if want := map[bool]string{false: "yes", true: ""}[own]; err != nil || string(data) != want {
			t.Fatalf("own %v: server saw %q (%v), want %q", own, data, err, want)
		}
		if err := s.Stop("web"); err != nil {
			t.Fatal(err)
		}
	}
}

// A start on a port another process holds (here this daemon) ends nothing
// and settles as blocked, naming the holder: the server is neither left
// starting nor wanted, and the next start is not ignored as one under way.
func TestBusyPortSettlesTheStart(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	if _, found := ports.Owner(context.Background(), port); !found {
		t.Skip("no tool here tells which process listens on a port (lsof, ss)")
	}
	s := hookServer(t, "sleep 60", config.RestartNo, func(sv *config.Server) { sv.Port = port })
	if err := s.Start("web", StartOptions{}); !errors.Is(err, ErrPortBusy) {
		t.Fatalf("Start = %v, want the port busy", err)
	}
	v := loopViewOf(s, "web")
	s.mu.Lock()
	holder := s.recs["web"].external
	s.mu.Unlock()
	if api.Status(v.Status) != api.Blocked || v.Wanted || holder == nil || holder.PID != os.Getpid() || holder.Start == "" {
		t.Fatalf("after the busy start: %s, wanted %v, holder %+v", v.Status, v.Wanted, holder)
	}
	waitFor(t, "the saved state without web", func() bool { return !slices.Contains(wantedNames(readState(t, s)), "web") })
	if err := s.Start("web", StartOptions{}); !errors.Is(err, ErrPortBusy) {
		t.Fatalf("the next start = %v, want the port busy", err)
	}
}

// The fifth automatic restart that fails gives the round up and fires
// on_crash exactly once, with the restarts it made. Each run is held for a
// second first, so its start is proven before it exits.
func TestCrashHookRunsOnceRestartsGiveUp(t *testing.T) {
	t.Parallel()
	s, out := crashHookSupervisor(t, "sleep 1; exit 3", config.RestartOnFailure, nil)
	if err := s.Start("web", StartOptions{}); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("web|3|%d|exited with code 3; gave up after %d restarts", loop.MaxRetries, loop.MaxRetries)
	calls := hookCalls(t, out, 60*time.Second)
	if len(calls) != 1 || calls[0] != want {
		t.Fatalf("calls = %q, want one %q", calls, want)
	}
}

// A policy of always gives up on clean exits the same way.
func TestCrashHookWhenAlwaysGivesUpOnCleanExits(t *testing.T) {
	t.Parallel()
	s, out := crashHookSupervisor(t, "sleep 1; exit 0", config.RestartAlways, nil)
	if err := s.Start("web", StartOptions{}); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("web|0|%d|exited on its own; gave up after %d restarts", loop.MaxRetries, loop.MaxRetries)
	calls := hookCalls(t, out, 60*time.Second)
	if len(calls) != 1 || calls[0] != want {
		t.Fatalf("calls = %q, want one %q", calls, want)
	}
}
