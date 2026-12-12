package supervisor

import (
	"log"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/shellenv"
)

func TestLoginEnvWaiterWakesWhenDisabled(t *testing.T) {
	state := stateDir(t)
	synctest.Test(t, func(t *testing.T) {
		s := bareSupervisor(t, &config.Config{Shell: "sh"}, state)
		release := make(chan struct{})
		defer close(release)
		s.env.SetReader(func() (shellenv.ShellRead, []string) {
			<-release
			return shellenv.ShellRead{}, nil
		})
		go s.Environ()
		synctest.Wait()
		got := make(chan []string, 1)
		go func() { got <- s.Environ() }()
		synctest.Wait()

		s.Apply(&config.Config{Shell: "sh", OwnEnv: true})
		synctest.Wait()
		select {
		case <-got:
		default:
			t.Error("existing caller still waits for the disabled login shell")
		}
	})
}

func TestEnvironUsesOneConfig(t *testing.T) {
	t.Setenv("SUPERVISOR_TEST_ENV", "daemon")
	old := t.TempDir()
	cfg := &config.Config{Shell: "sh", PathPrepend: []string{old}}
	s := bareSupervisor(t, cfg, stateDir(t))
	reading, release := make(chan struct{}), make(chan struct{})
	var started, released sync.Once
	defer released.Do(func() { close(release) })
	s.env.SetReader(func() (shellenv.ShellRead, []string) {
		started.Do(func() { close(reading) })
		<-release
		return shellenv.ShellRead{}, []string{"PATH=/bin", "SUPERVISOR_TEST_ENV=login"}
	})
	got := make(chan []string, 1)
	go func() { got <- s.Environ() }()
	receiveWithin(t, reading)

	middle, next := t.TempDir(), t.TempDir()
	s.Apply(&config.Config{Shell: "sh", PathPrepend: []string{middle}})
	s.Apply(&config.Config{Shell: "sh", OwnEnv: true, PathPrepend: []string{next}})
	released.Do(func() { close(release) })
	out := receiveWithin(t, got)
	prefix := filepath.SplitList(shellenv.Lookup(out, "PATH"))[0]
	mode := shellenv.Lookup(out, "SUPERVISOR_TEST_ENV")
	if !((prefix == old || prefix == middle) && mode == "login") && !(prefix == next && mode == "daemon") {
		t.Errorf("path_prepend from old config = %v, base = %q; no applied config has that pair", prefix == old, mode)
	}
}

type blockingShellLog struct {
	entered, release chan struct{}
	once             sync.Once
}

func (w *blockingShellLog) Write(b []byte) (int, error) {
	if strings.Contains(string(b), "login shell test-shell") {
		w.once.Do(func() { close(w.entered) })
		<-w.release
	}
	return len(b), nil
}

// Snapshot reads the cache under the supervisor lock, so a blocked log
// writer must not hold the cache lock.
func TestSnapshotDoesNotWaitForLoginShellLog(t *testing.T) {
	cfg := &config.Config{Shell: "sh"}
	s := bareSupervisor(t, cfg, stateDir(t))
	s.env.SetReader(func() (shellenv.ShellRead, []string) {
		return shellenv.ShellRead{Shell: "test-shell", Used: "test-shell"}, nil
	})
	w := &blockingShellLog{entered: make(chan struct{}), release: make(chan struct{})}
	original := log.Writer()
	log.SetOutput(w)
	defer log.SetOutput(original)
	var release sync.Once
	defer release.Do(func() { close(w.release) })
	getDone := make(chan struct{})
	go func() {
		s.Environ()
		close(getDone)
	}()
	receiveWithin(t, w.entered)
	snapshotDone := make(chan struct{})
	go func() {
		s.Snapshot(0)
		close(snapshotDone)
	}()
	select {
	case <-snapshotDone:
	case <-time.After(150 * time.Millisecond):
		t.Error("snapshot could not finish while the login-shell log write was blocked")
	}
	release.Do(func() { close(w.release) })
	receiveWithin(t, snapshotDone)
	receiveWithin(t, getDone)
}
