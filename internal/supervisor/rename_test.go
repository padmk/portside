package supervisor

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/procgroup"
)

// Renaming a stopped server to the name of a running worktree copy ends the
// copy first: the configured server never takes over the copy's process,
// and the name is the configured server's once the copy's group is gone.
func TestRenameOntoARunningCopyEndsTheCopy(t *testing.T) {
	t.Parallel()
	main, wt := repoWithWorktree(t)
	cfg := worktreeConfig(main)
	cfg.Shell = "sh"
	// Leave time for SIGTERM within waitFor even if the copy misses SIGINT.
	web := &cfg.Servers[1]
	web.Cmd, web.Health, web.Port, web.DependsOn = "exec sleep 60", "", 0, nil
	web.Stop = time.Second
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
