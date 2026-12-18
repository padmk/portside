package supervisor

import (
	"context"
	"log"
	"sync"
	"time"

	"github.com/padmk/portside/internal/api"
	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/holder"
	"github.com/padmk/portside/internal/ports"
	"github.com/padmk/portside/internal/shellenv"
	"github.com/padmk/portside/internal/supervisor/loop"
)

// history is a fixed-size ring of recent samples for sparklines, evenly
// spaced: a sample after a longer gap starts it over.
type history struct {
	cpu []float64
	mem []int64
	at  time.Time // when the last sample was added
}

const historyLen = 60

// SampleInterval is how often usage is sampled while a client shows it,
// and how often ports are checked; histories hold historyLen samples at
// this spacing.
const SampleInterval = 2 * time.Second

// IdleSampleInterval is how often usage is sampled while no client shows it.
const IdleSampleInterval = 30 * time.Second

// historyGap is the longest spacing kept within one history.
const historyGap = 3 * SampleInterval

func (h *history) add(cpu float64, mem int64, now time.Time) {
	if !h.at.IsZero() && now.Sub(h.at) > historyGap {
		h.reset()
	}
	h.at = now
	h.cpu = append(h.cpu, cpu)
	h.mem = append(h.mem, mem)
	if len(h.cpu) > historyLen {
		h.cpu = h.cpu[len(h.cpu)-historyLen:]
		h.mem = h.mem[len(h.mem)-historyLen:]
	}
}

func (h *history) reset() { h.cpu, h.mem, h.at = nil, nil, time.Time{} }

// WatchUsage registers a client that shows resource usage now, such as an
// open dashboard, and returns a function that unregisters it. While any is
// registered usage is sampled every SampleInterval; the first one gets a
// sample at once.
func (s *Supervisor) WatchUsage() func() {
	s.mu.Lock()
	s.usageWatchers++
	first := s.usageWatchers == 1
	s.mu.Unlock()
	if first {
		select {
		case s.sampleNow <- struct{}{}:
		default:
		}
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			s.usageWatchers--
			s.mu.Unlock()
		})
	}
}

// Run performs periodic bookkeeping until ctx ends: resource sampling,
// listening checks, detection of foreign processes on configured ports and
// scheduled runs and watched files.
func (s *Supervisor) Run(ctx context.Context) {
	tick := time.NewTicker(SampleInterval)
	defer tick.Stop()
	go s.runSchedules(ctx)
	go s.runWatches(ctx)
	go func() {
		prune := time.NewTicker(PruneInterval)
		defer prune.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-prune.C:
				s.pruneTemporary()
			}
		}
	}()
	knownExternal := map[string]int{}
	var lastUsage time.Time
	for {
		s.mu.Lock()
		watched := s.usageWatchers > 0
		s.mu.Unlock()
		usage := watched || time.Since(lastUsage) >= IdleSampleInterval-SampleInterval/2
		if usage {
			lastUsage = time.Now()
		}
		s.check(ctx, knownExternal, usage)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-s.sampleNow:
		}
	}
}

// A tool or port check runs outside the lock. Only the same record, run
// and configuration can take its result.
type sampleTarget struct {
	r   *rec
	run loop.RunID
	gen uint64
}

func (t sampleTarget) currentLocked(s *Supervisor) (loop.View, bool) {
	v, ok := s.snap.View(t.r.name)
	return v, ok && s.recs[t.r.name] == t.r && v.Run == t.run && s.snap.Applied.Gen == t.gen
}

type toolCheck struct {
	sampleTarget
	cfg config.Server
}

type portCheck struct {
	sampleTarget
	boundRun        loop.RunID
	port            int
	live, forwarded bool
	pid             int
	start           string
}

// check probes server ports and, with usage, samples the CPU
// and memory of their process trees (one ps call for all) and which tool a
// restart would use. A sample over a server's memory_limit is reported to
// the loop (OverMemory), and so is a port a blocked server waited for
// that is free now (PortFree). It signals a change only when something
// changed.
func (s *Supervisor) check(ctx context.Context, knownExternal map[string]int, usage bool) {
	var table map[int]procSample
	var idx procIndex
	if usage && s.anyLiveGroup() {
		table = s.processes(ctx)
		idx = indexProcesses(table)
	}
	now := time.Now()

	var tools []toolCheck
	var checks []portCheck
	var findings []loop.Event
	changed := false
	s.mu.Lock()
	cfg, gen := s.appliedLocked(), s.snap.Applied.Gen
	for _, v := range s.snap.Views {
		r := s.recs[v.Name]
		if r == nil || v.Dropped {
			continue
		}
		target := sampleTarget{r, v.Run, gen}
		info := s.snap.Runs[v.Run]
		live := info.Phase == loop.Live
		if live && usage && info.PGID > 1 {
			if m := s.metaLocked(v.Run); m != nil && m.Inputs != nil {
				tools = append(tools, toolCheck{target, r.cfg})
			}
			if cpu, mem, ok := treeUsage(table, idx, info.PGID); ok {
				r.cpu, r.mem = cpu, mem
				r.hist.add(cpu, mem, now)
				changed = true
				if ev := r.overMemory(v, info.Stopping); ev != nil {
					findings = append(findings, ev)
				}
			}
		}

		// Readiness checks already track starting and running servers.
		status := viewStatus(v, info, r.cfg.Oneshot)
		if r.cfg.Port <= 0 || status == api.Starting || status == api.Stopping || (live && status == api.Running) {
			continue
		}
		c := portCheck{sampleTarget: target, boundRun: r.boundRun, port: r.cfg.Port, live: live}
		if live {
			c.port = info.Port
		}
		if r.external != nil {
			c.pid, c.start = r.external.PID, r.external.Start
		}
		c.forwarded = s.forwardedFromLocked(r, live) != ""
		checks = append(checks, c)
	}
	s.mu.Unlock()
	for _, ev := range findings {
		s.inform(ev)
	}

	if s.checkTools(ctx, cfg, tools) {
		changed = true
	}
	for _, c := range checks {
		listening, owner := c.probe(ctx, knownExternal[c.r.name])
		updated, free := s.applyPortCheck(c, listening, owner, knownExternal)
		changed = changed || updated
		if free {
			s.inform(loop.PortFree{Name: c.r.name})
		}
	}
	if changed {
		s.changes.Notify()
	}
	if s.exposureDue(usage, now) {
		s.checkExposure(ctx, table, now)
	}
}

// anyLiveGroup reports whether a run has a process group to sample, so an
// idle daemon with every server stopped reads no process table. A run that
// goes live after this check is sampled on the next tick.
func (s *Supervisor) anyLiveGroup() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range s.snap.Views {
		if r := s.recs[v.Name]; r == nil || v.Dropped {
			continue
		}
		if info := s.snap.Runs[v.Run]; info.Phase == loop.Live && info.PGID > 1 {
			return true
		}
	}
	return false
}

func (r *rec) overMemory(v loop.View, stopping bool) loop.Event {
	limit := r.cfg.MemoryLimit
	if limit.Bytes <= 0 || r.mem <= limit.Bytes || stopping {
		return nil
	}
	note := "used " + limit.Over(r.mem) + ", over memory_limit " + limit.String()
	logLine(r.logs, true, note+", stopping")
	log.Printf("%s: %s; stopping it", v.Name, note)
	return loop.OverMemory{Name: v.Name, Record: v.ID, Run: v.Run, Note: note}
}

// Files such as a new .envrc change which tool a restart would use.
func (s *Supervisor) checkTools(ctx context.Context, cfg *config.Config, tools []toolCheck) bool {
	if len(tools) == 0 {
		return false
	}
	base := s.env.Get(ctx, cfg.OwnEnv, nil)
	changed := false
	for _, t := range tools {
		if ctx.Err() != nil {
			break
		}
		key := shellenv.ToolKey(base, t.cfg, cfg)
		s.mu.Lock()
		if _, ok := t.currentLocked(s); ok && (t.r.detected == nil || *t.r.detected != key) {
			t.r.detected = &key
			changed = true
		}
		s.mu.Unlock()
	}
	return changed
}

// probe returns a new external owner only when the old one needs refreshing.
func (c portCheck) probe(ctx context.Context, knownPort int) (bool, *ports.Listener) {
	// A forwarded port answers from the other computer; nothing here holds it.
	if c.forwarded || !ports.Listening(c.port) {
		return false, nil
	}
	if c.live || (knownPort == c.port && c.pid != 0 && c.start != "" && holder.HostProcs().Token(c.pid) == c.start) {
		return true, nil
	}
	owner, ok := ports.Owner(ctx, c.port)
	if !ok {
		return true, &ports.Listener{Port: c.port}
	}
	owner = holder.HostProcs().IdentifyOne(ctx, owner)
	return true, &owner
}

func (s *Supervisor) applyPortCheck(c portCheck, listening bool, owner *ports.Listener, knownExternal map[string]int) (changed, free bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := c.currentLocked(s)
	r := c.r
	if !ok || v.Dropped || r.boundRun != c.boundRun || c.live != (s.snap.Runs[v.Run].Phase == loop.Live) {
		return false, false
	}
	switch {
	case c.live:
		changed = r.listening != listening
		r.listening = listening
	case !listening:
		changed = r.external != nil
		r.external = nil
		delete(knownExternal, r.name)
		free = v.Status == loop.Blocked
	case owner != nil:
		changed = r.external == nil || !r.external.Same(*owner)
		r.external = owner
		knownExternal[r.name] = c.port
	}
	return changed, free
}
