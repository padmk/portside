package supervisor

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/padmk/portside/internal/config"
)

// While a rename waits for the old server's group to end, the new name is
// not there to start: a Start of it during the wait never gives the server
// two groups.
func TestRenameHidesTheNewNameUntilTheOldGroupIsGone(t *testing.T) {
	s, pgid, stopped := stoppingGroup(t)
	cfg := *s.cfg
	sv := s.procs["web"].cfg
	sv.Name = "renamed"
	cfg.Servers = []config.Server{sv}
	applied := make(chan struct{})
	go func() { s.Apply(&cfg); close(applied) }()
	for done := false; !done; {
		select {
		case <-applied:
			done = true
		default:
		}
		if err := s.Start("renamed", StartOptions{}); err == nil {
			if syscall.Kill(-pgid, 0) == nil {
				t.Fatal("the new name started while the old group was still alive")
			}
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	<-applied
	<-stopped
}

// Renaming a stopped server to the name of a running worktree copy ends the
// copy first: the configured server never takes over the copy's process.
func TestRenameOntoARunningCopyEndsTheCopy(t *testing.T) {
	main, wt := repoWithWorktree(t)
	cfg := worktreeConfig(main)
	cfg.Shell = "sh"
	cfg.Servers[1].Cmd, cfg.Servers[1].Health, cfg.Servers[1].Port, cfg.Servers[1].DependsOn = "sleep 60", "", 0, nil
	if err := os.MkdirAll(filepath.Join(wt, "apps", "web"), 0o700); err != nil {
		t.Fatal(err)
	}
	s := New(cfg, t.TempDir())
	s.env.env, s.env.fetched = os.Environ(), time.Now()
	t.Cleanup(func() { s.Shutdown(nil) })
	name, err := s.ForCheckout("web", wt)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(name, StartOptions{}); err != nil {
		t.Fatal(err)
	}
	copyPID := viewOf(s, name).PID
	if copyPID == 0 {
		t.Fatalf("the copy did not start: %+v", viewOf(s, name))
	}
	renamed := *cfg
	renamed.Servers = append([]config.Server(nil), cfg.Servers...)
	renamed.Servers[1].Name = name
	s.Apply(&renamed)
	if syscall.Kill(-copyPID, 0) == nil {
		t.Error("the copy's group outlived the rename onto its name")
	}
	if v := viewOf(s, name); v.PID != 0 || v.Temporary || s.IsTemporary(name) {
		t.Errorf("%s after the rename: %+v", name, v)
	}
}
