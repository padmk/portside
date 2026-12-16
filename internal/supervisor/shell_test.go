package supervisor

import (
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/padmk/portside/internal/api"
	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/shellenv"
)

// readinessLoops counts the goroutines that watch a run's readiness.
func readinessLoops() int {
	buf := make([]byte, 1<<20)
	return strings.Count(string(buf[:runtime.Stack(buf, true)]), "(*Supervisor).watchRun(")
}

// A run's readiness checks end with the run: a server started and stopped
// again and again leaves no checks behind that go on probing its port.
func TestReadinessChecksEndWithTheirRun(t *testing.T) {
	s := lifecycleSupervisor(t, "sleep 60", config.RestartNo)
	before := readinessLoops()
	for range 3 {
		if err := s.Start("web", StartOptions{}); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "web running", func() bool { return viewOf(s, "web").Status == api.Running })
		if err := s.Stop("web"); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "the ended runs' readiness checks to stop", func() bool { return readinessLoops() <= before })
}

// A configuration applies, and the servers' views are read, while the
// login shell's environment is being read: the read, which may take
// seconds, holds neither the supervisor's lock nor the environment's. Its
// result goes only to callers that still use the login environment: one
// that asked before login_env = false applied gets the daemon's own, and
// the read is kept for when the setting is back.
func TestApplyDoesNotWaitForTheLoginShell(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{Shell: "sh", Port: 19000, Servers: []config.Server{{Name: "web", Cmd: "sleep 60", Dir: t.TempDir(), Enabled: true}}}
	s := openAt(cfg, stateDir(t))
	t.Cleanup(func() { s.Shutdown(nil) })
	reading, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	s.env.SetReader(func() (shellenv.ShellRead, []string) {
		once.Do(func() { close(reading) })
		<-release
		return shellenv.ShellRead{Shell: "/bin/sh", Used: "/bin/sh"}, []string{"PATH=/usr/bin:/bin", "FROM_LOGIN=1"}
	})
	var released sync.Once
	t.Cleanup(func() { released.Do(func() { close(release) }) })
	got := make(chan []string, 1)
	go func() { got <- s.Environ() }()
	select {
	case <-reading:
	case <-time.After(5 * time.Second):
		t.Fatal("the login shell was not read")
	}

	own := *cfg
	own.OwnEnv = true
	applied := make(chan struct{})
	go func() {
		s.apply(&own)
		s.Snapshot(19000)
		close(applied)
	}()
	select {
	case <-applied:
	case <-time.After(2 * time.Second):
		t.Fatal("Apply waited for the login shell's read")
	}

	released.Do(func() { close(release) })
	select {
	case env := <-got:
		if shellenv.Lookup(env, "FROM_LOGIN") != "" {
			t.Error("a caller got the login environment after login_env = false applied")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the environment was not returned after the read")
	}
	s.apply(cfg)
	if shellenv.Lookup(s.Environ(), "FROM_LOGIN") != "1" {
		t.Error("the read was not kept for login_env = true")
	}
}

func receiveWithin[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case item := <-ch:
		return item
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the test interleaving")
		var zero T
		return zero
	}
}
