package supervisor

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/logbuf"
	"github.com/padmk/portside/internal/supervisor/host"
	"github.com/padmk/portside/internal/supervisor/loop"
)

func TestUsageSamplesAllTreesTogether(t *testing.T) {
	t.Parallel()
	table := map[int]procSample{
		10: {cpu: 1.5, rss: 100},
		11: {ppid: 10, cpu: 2, rss: 40},
		12: {ppid: 11, cpu: 1, rss: 10},
		20: {cpu: 3, rss: 200},
	}
	reads := 0
	s := &Supervisor{
		snap: host.NewSnapshot(loop.AppliedConfig{Global: &config.Config{}},
			[]loop.View{{Name: "web", Run: "a", Status: loop.Running}, {Name: "db", Run: "b", Status: loop.Running}},
			map[loop.RunID]host.RunInfo{"a": {Phase: loop.Live, PGID: 10}, "b": {Phase: loop.Live, PGID: 20}}, false),
		recs: map[string]*rec{
			"web": {name: "web", logs: logbuf.NewMemoryLog()},
			"db":  {name: "db", logs: logbuf.NewMemoryLog()},
		},
		exposureAt: time.Now(),
		processes: func(context.Context) map[int]procSample {
			reads++
			return table
		},
	}
	s.check(t.Context(), map[string]int{}, false)
	if reads != 0 {
		t.Fatal("port check read the process table")
	}
	sampleUsage(s)
	if reads != 1 {
		t.Fatalf("one sample of two servers read the process table %d times", reads)
	}
	// A missing process contributes no new sample, not even a zero.
	delete(table, 10)
	sampleUsage(s)
	web, db := viewOf(s, "web"), viewOf(s, "db")
	if web.CPU != 4.5 || web.Mem != 150 || !slices.Equal(web.CPUHistory, []float64{4.5}) || !slices.Equal(web.MemHistory, []int64{150}) {
		t.Errorf("web tree: CPU %v %v, memory %d %v", web.CPU, web.CPUHistory, web.Mem, web.MemHistory)
	}
	if !slices.Equal(db.CPUHistory, []float64{3, 3}) || !slices.Equal(db.MemHistory, []int64{200, 200}) {
		t.Errorf("db tree: CPU %v, memory %v", db.CPUHistory, db.MemHistory)
	}
}

// With every server stopped, a usage sample reads no process table.
func TestUsageSampleSkipsProcessTableWithoutLiveRuns(t *testing.T) {
	t.Parallel()
	reads := 0
	s := &Supervisor{
		snap: host.NewSnapshot(loop.AppliedConfig{Global: &config.Config{}},
			[]loop.View{{Name: "web", Run: "a", Status: loop.Stopped}, {Name: "db"}},
			map[loop.RunID]host.RunInfo{"a": {Phase: loop.Ended, PGID: 10}}, false),
		recs: map[string]*rec{
			"web": {name: "web", logs: logbuf.NewMemoryLog()},
			"db":  {name: "db", logs: logbuf.NewMemoryLog()},
		},
		exposureAt: time.Now(),
		processes: func(context.Context) map[int]procSample {
			reads++
			return nil
		},
	}
	sampleUsage(s)
	if reads != 0 {
		t.Fatalf("a usage sample with no live run read the process table %d times", reads)
	}
}

// A member of a run's process group whose parent exited (a worker
// reparented to init) counts towards its usage, also once the group's
// leader is gone, with its own children; a process outside the group and
// its tree does not. Listener checks find such a member too.
func TestUsageCountsReparentedGroupMembers(t *testing.T) {
	t.Parallel()
	table := map[int]procSample{
		10: {ppid: 5, pgid: 10, cpu: 1, rss: 100},
		30: {ppid: 1, pgid: 10, cpu: 2, rss: 500},
		31: {ppid: 30, pgid: 31, cpu: 1, rss: 50},
		40: {ppid: 1, pgid: 40, cpu: 4, rss: 900},
	}
	if cpu, mem, alive := treeUsage(table, indexProcesses(table), 10); !alive || cpu != 4 || mem != 650 {
		t.Errorf("with its leader: CPU %v, memory %d, alive %v; want 4, 650, true", cpu, mem, alive)
	}
	delete(table, 10)
	if cpu, mem, alive := treeUsage(table, indexProcesses(table), 10); !alive || cpu != 3 || mem != 550 {
		t.Errorf("without its leader: CPU %v, memory %d, alive %v; want 3, 550, true", cpu, mem, alive)
	}
	for pid, want := range map[int]bool{30: true, 31: true, 40: false} {
		if got := inProcessTree(table, pid, 10); got != want {
			t.Errorf("inProcessTree(%d) = %v, want %v", pid, got, want)
		}
	}
}
