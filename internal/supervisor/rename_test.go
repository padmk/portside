package supervisor

import (
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/padmk/portside/internal/api"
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
	s.Apply(&renamed)
	waitFor(t, "the copy's group to end", func() bool {
		live, err := procgroup.Live(copyPID)
		return err == nil && !live
	})
	waitFor(t, "the configured server under the copy's name", func() bool {
		v := viewOf(s, name)
		return !v.Temporary && !s.IsTemporary(name) && v.PID != copyPID
	})
}

// A rename's start is not lost when another host event publishes a
// snapshot before the reload applies: the renamed server runs, or its
// failure is on its row.
func TestRenameStartSurvivesAStaleSnapshot(t *testing.T) {
	s := lifecycleSupervisor(t, "sleep 60", config.RestartNo)
	if err := s.Start("web", StartOptions{}); err != nil {
		t.Fatal(err)
	}
	cfg := *s.Config()
	cfg.Servers = slices.Clone(cfg.Servers)
	cfg.Servers[0].Name = "renamed"
	s.mu.Lock()
	rev := s.snap.Applied.Rev
	s.mu.Unlock()
	read := s.prepareRead(&cfg, rev, "", s.Renaming("web", "renamed"))
	s.ApplyRead(nil, rev+"-changed", "", Rename{}) // a host event publishes the snapshot the reload is applied over
	s.sendRead(read)
	waitFor(t, "the renamed server to run or show its failure", func() bool {
		v := viewOf(s, "renamed")
		return v.Status == api.Running || v.Note != ""
	})
}

// A Stop of the old name that lands after the rename was decided, but
// before its reload applies, wins: the Stop's intent holds and the
// renamed server does not start.
func TestRenameAfterAStopOfTheOldNameStartsNothing(t *testing.T) {
	s := lifecycleSupervisor(t, "sleep 60", config.RestartNo)
	if err := s.Start("web", StartOptions{}); err != nil {
		t.Fatal(err)
	}
	cfg := *s.Config()
	cfg.Servers = slices.Clone(cfg.Servers)
	cfg.Servers[0].Name = "renamed"
	rename := s.Renaming("web", "renamed")
	if err := s.Stop("web"); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	rev := s.snap.Applied.Rev
	s.mu.Unlock()
	if why := s.ApplyRead(&cfg, rev, "", rename); why != "" {
		t.Fatalf("the reload answered %q", why)
	}
	if v := viewOf(s, "renamed"); v.Wanted || v.Status != api.Stopped || v.PID != 0 {
		t.Fatalf("the renamed server was started after the old name's Stop: %+v", v)
	}
}
