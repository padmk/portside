package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/paths"
	"github.com/padmk/portside/internal/stopmark"
)

// fakeUninstall replaces the service manager for one test and records
// the stop marker each call found.
func fakeUninstall(t *testing.T) *[]stopmark.Kind {
	t.Helper()
	var calls []stopmark.Kind
	old := uninstallService
	uninstallService = func() error {
		calls = append(calls, stopmark.Read())
		return nil
	}
	t.Cleanup(func() { uninstallService = old })
	return &calls
}

// shortStopAll bounds every stop-all of one test by d.
func shortStopAll(t *testing.T, d time.Duration) {
	t.Helper()
	old := stopAllDeadline
	stopAllDeadline = func(*config.Config) time.Time { return time.Now().Add(d) }
	t.Cleanup(func() { stopAllDeadline = old })
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// `service uninstall` with a run it cannot end (its spec.json cannot be
// read, so it is never signalled) removes the registration first, fails
// at the stop-all's deadline naming the run, and keeps the run
// directories, the state directory and the lock file.
func TestUninstallWithASurvivorKeepsTheState(t *testing.T) {
	cfg, state, _ := isolateDaemon(t)
	calls := fakeUninstall(t)
	shortStopAll(t, 2*time.Second)
	run := filepath.Join(paths.ShimsDir(state), "u1")
	if err := os.MkdirAll(run, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(run, "spec.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	e, _, stderr := testEnv(cfg)
	err := cmdService(e, []string{"uninstall"})
	if err == nil {
		t.Fatal("uninstall with a run it cannot end succeeded")
	}
	if len(*calls) != 1 || (*calls)[0] != stopmark.All {
		t.Fatalf("service manager calls %v, want one, after the marker all", *calls)
	}
	if !strings.Contains(stderr.String(), "u1") {
		t.Errorf("stderr %q does not name the run left", stderr.String())
	}
	for _, path := range []string{run, state, filepath.Join(state, paths.LockName)} {
		if !exists(path) {
			t.Errorf("uninstall with a survivor removed %s", path)
		}
	}
}

// `service uninstall` that ends every run removes the run directories and
// keeps the lock file: a command that opened it before (a daemon start
// waiting for the lock) and one that opens it after lock the same file.
func TestUninstallRemovesTheRunsAndKeepsTheLockFile(t *testing.T) {
	cfg, state, _ := isolateDaemon(t)
	fakeUninstall(t)
	shortStopAll(t, 5*time.Second)
	if err := os.MkdirAll(filepath.Join(paths.ShimsDir(state), ".trash-x"), 0o700); err != nil {
		t.Fatal(err)
	}
	lockPath := filepath.Join(state, paths.LockName)
	opened, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	e, stdout, stderr := testEnv(cfg)
	if err := cmdService(e, []string{"uninstall"}); err != nil {
		t.Fatalf("uninstall: %v\n%s", err, stderr)
	}
	if !strings.Contains(stdout.String(), stoppedEverything) {
		t.Errorf("stdout %q", stdout)
	}
	if exists(paths.ShimsDir(state)) {
		t.Errorf("uninstall that ended every run left %s", paths.ShimsDir(state))
	}
	before, err := opened.Stat()
	if err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(lockPath)
	if err != nil || !os.SameFile(before, after) {
		t.Errorf("the lock file was removed or replaced by uninstall: %v", err)
	}
}

// `daemon stop`, `daemon stop --all` and `service uninstall` work before
// any daemon created the state directory: the marker creates it, and
// uninstall still removes the registration.
func TestStopsWithoutAStateDirectory(t *testing.T) {
	for _, args := range [][]string{{"daemon", "stop"}, {"daemon", "stop", "--all"}, {"service", "uninstall"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			cfg, state, _ := isolateDaemon(t)
			calls := fakeUninstall(t)
			shortStopAll(t, 5*time.Second)
			if err := os.Remove(state); err != nil {
				t.Fatal(err)
			}
			e, _, stderr := testEnv(cfg)
			var err error
			if args[0] == "daemon" {
				err = cmdDaemon(e, args[1:])
			} else {
				err = cmdService(e, args[1:])
			}
			if err != nil {
				t.Fatalf("%v: %v\n%s", args, err, stderr)
			}
			if args[0] == "service" && len(*calls) != 1 {
				t.Errorf("service manager calls %v, want one", *calls)
			}
			if stopmark.Read() == stopmark.None {
				t.Error("no stop marker was written")
			}
		})
	}
}
