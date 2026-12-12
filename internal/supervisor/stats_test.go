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
