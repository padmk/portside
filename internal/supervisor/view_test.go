package supervisor

import (
	"testing"
	"time"

	"github.com/padmk/portside/internal/api"
	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/logbuf"
	"github.com/padmk/portside/internal/ports"
	"github.com/padmk/portside/internal/supervisor/host"
	"github.com/padmk/portside/internal/supervisor/loop"
	"github.com/padmk/portside/internal/supervisor/runview"
)

func TestReplacementRunStartsWithFreshDiagnostics(t *testing.T) {
	t.Parallel()
	def := config.Server{Name: "web", Port: 4802, Dir: t.TempDir()}
	cfg := &config.Config{Servers: []config.Server{def}}
	s := &Supervisor{
		recs: map[string]*rec{}, watches: map[loop.RunID]*runWatch{}, logBufs: map[string]*logbuf.LogBuffer{},
		now: time.Now,
	}
	r := s.addRecLocked(def, nil, false)
	take := func(run loop.RunID, phase loop.Phase, status loop.Status) api.View {
		if s.snap != nil {
			s.snap.Supersede()
		}
		s.took(host.NewSnapshot(loop.AppliedConfig{Gen: 1, Global: cfg},
			[]loop.View{{ID: "r1", Name: def.Name, Run: run, Status: status}},
			map[loop.RunID]host.RunInfo{run: {Server: def.Name, Phase: phase, Port: def.Port}}, false))
		return s.Snapshot(19000)[0]
	}
	take("first", loop.Live, loop.Running)
	now := time.Now()
	s.recordReadiness("first", watchDef{server: def.Name, port: def.Port},
		probeResult{ready: true, host: "::1"}, now, now)
	r.listenPorts, r.missingSince = []int{4803}, now
	r.exposure, r.kind = ports.Network, "vite"
	r.external = &ports.Listener{Port: def.Port, PID: 9000}
	r.cpu, r.mem = 9, 100
	r.hist.add(r.cpu, r.mem, now)
	key := "old tool"
	r.detected, r.readyAt = &key, now
	if v := take("first", loop.Live, loop.Running); v.URL != "http://[::1]:4802" || len(v.CPUHistory) != 1 || v.Kind != "vite" {
		t.Fatalf("same-run snapshot lost diagnostics: %+v", v)
	}
	v := take("second", loop.Spawning, loop.Starting)
	if v.URL != "http://127.0.0.1:4802" || v.Listening || len(v.ListenPorts) != 0 ||
		v.Exposure != "" || v.Kind != "" || v.NetworkWarning || v.External != nil ||
		v.CPU != 0 || v.Mem != 0 || len(v.CPUHistory) != 0 || len(v.MemHistory) != 0 ||
		r.detected != nil || !r.readyAt.IsZero() || !r.missingSince.IsZero() || !r.hist.at.IsZero() {
		t.Errorf("replacement inherited diagnostics: %+v", v)
	}
	s.recordReadiness("first", watchDef{server: def.Name, port: def.Port},
		probeResult{ready: true, host: "::1"}, now, now)
	if v := s.Snapshot(19000)[0]; v.URL != "http://127.0.0.1:4802" || v.Listening {
		t.Errorf("old probe changed the replacement: %+v", v)
	}
	// A late exit has no samples of the new run.
	r.cpu, r.mem, r.listening = 2, 20, true
	s.ending = true // The synthetic supervisor has no state writer.
	s.fireEffects(host.Fired{E: runview.FireEffects{Server: def.Name}, Run: loop.Run{
		ID: "first", Record: "r1", Exit: runview.Evidence{Known: true, Code: 3},
	}})
	if v := s.Snapshot(19000)[0]; v.CPU != 2 || v.Mem != 20 || !v.Listening {
		t.Errorf("late exit lost new samples: %+v", v)
	}
	// A failed stage can supply a holder to the blocked view after release.
	holder := &ports.Listener{Port: def.Port, PID: 9001}
	r.external = holder
	if v := take("", 0, loop.Blocked); v.External != holder {
		t.Errorf("release lost the blocked port's holder: %+v", v)
	}

}
