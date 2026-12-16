package supervisor

import (
	"context"
	"testing"

	"github.com/padmk/portside/internal/config"
)

// ManagedRun finds a process by its process group first, so a member whose
// parent exited (reparented to pid 1) still belongs to its run; a process
// in a group of its own belongs through its parents; another does not.
func TestManagedRun(t *testing.T) {
	t.Parallel()
	s := lifecycleSupervisor(t, "sleep 60", config.RestartNo)
	if err := s.Start("web", StartOptions{}); err != nil {
		t.Fatal(err)
	}
	var pgid int
	waitFor(t, "web's process group", func() bool {
		pgid = viewOf(s, "web").PID
		return pgid != 0
	})
	const orphan, ownGroup, foreign = 1 << 22, 1<<22 + 1, 1<<22 + 2
	s.processes = func(context.Context) map[int]procSample {
		return map[int]procSample{
			pgid:     {ppid: 1, pgid: pgid},
			orphan:   {ppid: 1, pgid: pgid},
			ownGroup: {ppid: pgid, pgid: ownGroup},
			foreign:  {ppid: 1, pgid: foreign},
		}
	}
	for pid, want := range map[int]bool{pgid: true, orphan: true, ownGroup: true, foreign: false} {
		if name, _, ok := s.ManagedRun(pid); ok != want || (ok && name != "web") {
			t.Errorf("pid %d: %q, %v; want managed %v", pid, name, ok, want)
		}
	}
}
