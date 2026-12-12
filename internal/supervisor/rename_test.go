package supervisor

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/procgroup"
)

// While a rename waits for the old server's group to end, the new name
// does not start: a Start of it during the wait returns only once it has
// launched, which is after the old group is gone, so the server never has
// two groups.
func TestRenameHidesTheNewNameUntilTheOldGroupIsGone(t *testing.T) {
	s, pgid, stopped := stoppingGroup(t)
	cfg := *s.Config()
	sv := s.recFor("web").cfg
	sv.Name = "renamed"
	cfg.Servers = []config.Server{sv}
	applied := make(chan struct{})
	go func() { s.apply(&cfg); close(applied) }()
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
// copy first: the configured server never takes over the copy's process,
// and the name is the configured server's once the copy's group is gone.
func TestRenameOntoARunningCopyEndsTheCopy(t *testing.T) {
	main, wt := repoWithWorktree(t)
	cfg := worktreeConfig(main)
	cfg.Shell = "sh"
	cfg.Servers[1].Cmd, cfg.Servers[1].Health, cfg.Servers[1].Port, cfg.Servers[1].DependsOn = "sleep 60", "", 0, nil
	if err := os.MkdirAll(filepath.Join(wt, "apps", "web"), 0o700); err != nil {
		t.Fatal(err)
	}
	s := testSupervisor(t, cfg, stateDir(t))
	name, err := s.ForCheckout("web", wt, time.Now().Add(time.Minute))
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
	s.apply(&renamed)
	waitFor(t, "the copy's group to end", func() bool {
		live, err := procgroup.Live(copyPID)
		return err == nil && !live
	})
	waitFor(t, "the configured server under the copy's name", func() bool {
		v := viewOf(s, name)
		return !v.Temporary && !s.IsTemporary(name) && v.PID != copyPID
	})
}
