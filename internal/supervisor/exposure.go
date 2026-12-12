package supervisor

import (
	"context"
	"time"

	"github.com/padmk/portside/internal/api"
	"github.com/padmk/portside/internal/discover"
	"github.com/padmk/portside/internal/ports"
	"github.com/padmk/portside/internal/supervisor/loop"
)

// ExposureInterval is how often the listening addresses of running servers
// are read again; a server that becomes ready is read at once.
const ExposureInterval = IdleSampleInterval

// NetworkWarning reports whether a listener with exposure e should be
// pointed out: it is reachable from the network and its server does not set
// `lan = true`. Tailnet-only and loopback listeners are not.
func NetworkWarning(e ports.Exposure, lan bool) bool {
	return e == ports.Network && !lan
}

// SetTailnet sets how checkExposure learns this machine's Tailscale
// addresses, so a listener on one of them counts as tailnet; without it
// such listeners count as reachable from the network.
func (s *Supervisor) SetTailnet(own ports.TailnetAddrs) {
	s.mu.Lock()
	s.tailnet = own
	s.mu.Unlock()
}

// requestExposureLocked asks Run to read listening addresses at its next
// check, which it makes at once.
func (s *Supervisor) requestExposureLocked() {
	s.exposureWanted = true
	select {
	case s.sampleNow <- struct{}{}:
	default:
	}
}

// exposureDue reports whether check should read listening addresses: when
// asked, and every ExposureInterval along with a usage sample (whose process
// table it reuses), so it adds one lsof call and no ps call.
func (s *Supervisor) exposureDue(usage bool, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exposureWanted || (usage && now.Sub(s.exposureAt) >= ExposureInterval-SampleInterval/2)
}

// checkExposure classifies the listening addresses of every running
// server: those on its port, whoever holds them (a compose stack's are held
// by the container runtime), and those of its process tree on other ports.
// table may be nil, in which case it is read here.
func (s *Supervisor) checkExposure(ctx context.Context, table map[int]procSample, now time.Time) {
	type target struct {
		r        *rec
		pid      int
		run      loop.RunID
		port     int
		dir, cmd string
	}
	var targets []target
	s.mu.Lock()
	s.exposureWanted, s.exposureAt = false, now
	own := s.tailnet
	for _, v := range s.snap.Views {
		r := s.recs[v.Name]
		info, live := s.snap.Runs[v.Run]
		if r == nil || v.Dropped || !live || info.Phase != loop.Live || info.PGID <= 1 || viewStatus(v, info, r.cfg.Oneshot) != api.Running {
			continue
		}
		dir, cmd := r.cfg.Dir, r.cfg.Cmd
		if m := s.metaLocked(v.Run); m != nil {
			dir, cmd = m.Def.Dir, m.Def.Cmd
		}
		targets = append(targets, target{r, info.PGID, v.Run, info.Port, dir, cmd})
	}
	s.mu.Unlock()
	if len(targets) == 0 {
		return
	}
	socks := ports.Sockets(ctx)
	if table == nil {
		table = sampleProcesses(ctx)
	}
	found := make([]ports.Exposure, len(targets))
	kinds := make([]string, len(targets))
	for i, t := range targets {
		found[i] = serverExposure(socks, t.port, func(pid int) bool { return inProcessTree(table, pid, t.pid) }, own)
		if found[i] == ports.Network {
			// The dashboard's fix hint depends on the tool.
			kinds[i] = discover.CommandKind(t.dir, t.cmd)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := false
	for i, t := range targets {
		v, ok := s.snap.View(t.r.name)
		if ok && s.recs[t.r.name] == t.r && v.Run == t.run && (t.r.exposure != found[i] || t.r.kind != kinds[i]) {
			t.r.exposure, t.r.kind = found[i], kinds[i]
			changed = true
		}
	}
	if changed {
		s.changedLocked()
	}
}

// serverExposure classifies the addresses of the listeners on port and of
// those owned by the server's processes (owns) on any port; own gives this
// machine's Tailscale addresses.
func serverExposure(socks []ports.Listener, port int, owns func(pid int) bool, own ports.TailnetAddrs) ports.Exposure {
	var addrs []string
	for _, l := range socks {
		if (port > 0 && l.Port == port) || owns(l.PID) {
			addrs = append(addrs, l.Addresses...)
		}
	}
	return ports.Classify(addrs, own)
}
