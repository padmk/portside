package supervisor

import (
	"context"
	"errors"
	"log"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/ports"
	"github.com/padmk/portside/internal/shellenv"
	"github.com/padmk/portside/internal/supervisor/loop"
)

// procSample is one row of `ps`: parent, process group, resident memory in
// bytes and CPU percent.
type procSample struct {
	ppid int
	pgid int
	rss  int64
	cpu  float64
}

// sampleProcesses reads the process table once. It works on macOS and Linux.
func sampleProcesses(ctx context.Context) map[int]procSample {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ps", "-A", "-o", "pid=,ppid=,pgid=,rss=,%cpu=").Output()
	if err != nil {
		return nil
	}
	res := make(map[int]procSample, 512)
	for line := range strings.SplitSeq(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 5 {
			continue
		}
		pid, err1 := strconv.Atoi(f[0])
		ppid, err2 := strconv.Atoi(f[1])
		pgid, err3 := strconv.Atoi(f[2])
		rss, err4 := strconv.ParseInt(f[3], 10, 64)
		cpu, err5 := strconv.ParseFloat(strings.Replace(f[4], ",", ".", 1), 64)
		if err := errors.Join(err1, err2, err3, err4, err5); err != nil {
			continue // a row this parser does not know; the rest still count
		}
		res[pid] = procSample{ppid: ppid, pgid: pgid, rss: rss * 1024, cpu: cpu}
	}
	return res
}

// treeUsage sums CPU and memory over root and all of its descendants.
func treeUsage(table map[int]procSample, children map[int][]int, root int) (cpu float64, mem int64, alive bool) {
	if _, ok := table[root]; !ok {
		return 0, 0, false
	}
	stack := []int{root}
	seen := map[int]bool{}
	for len(stack) > 0 {
		p := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[p] {
			continue
		}
		seen[p] = true
		s := table[p]
		cpu += s.cpu
		mem += s.rss
		stack = append(stack, children[p]...)
	}
	return cpu, mem, true
}

func childIndex(table map[int]procSample) map[int][]int {
	idx := make(map[int][]int, len(table))
	for pid, s := range table {
		idx[s.ppid] = append(idx[s.ppid], pid)
	}
	return idx
}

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

// check checks the ports of all servers and, with usage, samples the CPU
// and memory of their process trees (one ps call for all) and which tool a
// restart would use. A sample over a server's memory_limit is reported to
// the loop (OverMemory), and so is a port a blocked server waited for
// that is free now (PortFree). It signals a change only when something
// changed.
func (s *Supervisor) check(ctx context.Context, knownExternal map[string]int, usage bool) {
	var table map[int]procSample
	var children map[int][]int
	if usage {
		table = s.processes(ctx)
		children = childIndex(table)
	}
	now := time.Now()

	type check struct {
		r        *rec
		name     string
		port     int
		alive    bool
		run      loop.RunID
		boundRun loop.RunID
		pid      int
		start    string
	}
	var checks []check
	var findings []loop.Event
	changed := false
	forwarded := map[string]bool{} // stopped servers whose port forwards to another computer
	type detection struct {
		r   *rec
		run loop.RunID
		cfg config.Server
	}
	var detections []detection
	s.mu.Lock()
	cfg, gen := s.appliedLocked(), s.snap.Applied.Gen
	for _, v := range s.snap.Views {
		r := s.recs[v.Name]
		if r == nil || v.Dropped {
			continue
		}
		info, live := s.snap.Runs[v.Run]
		live = live && info.Phase == loop.Live
		if live && usage && info.PGID > 1 {
			if m := s.metaLocked(v.Run); m != nil && m.Inputs != nil {
				detections = append(detections, detection{r, v.Run, r.cfg})
			}
			cpu, mem, ok := treeUsage(table, children, info.PGID)
			if ok {
				r.cpu, r.mem = cpu, mem
				r.hist.add(cpu, mem, now)
				changed = true
				if limit := r.cfg.MemoryLimit; limit.Bytes > 0 && mem > limit.Bytes && !info.Stopping {
					note := "used " + limit.Over(mem) + ", over memory_limit " + limit.String()
					logLine(r.logs, true, note+", stopping")
					log.Printf("%s: %s; stopping it", v.Name, note)
					findings = append(findings, loop.OverMemory{Name: v.Name, Record: v.ID, Run: v.Run, Note: note})
				}
			}
		}
		// The readiness checks keep the listener of a starting or running
		// server current.
		status := viewStatus(v, info, r.cfg.Oneshot)
		if r.cfg.Port > 0 && status != Starting && status != Stopping && !(live && status == Running) {
			port := r.cfg.Port
			if live {
				port = info.Port
			}
			pid, start := 0, ""
			if r.external != nil {
				pid, start = r.external.PID, r.external.Start
			}
			checks = append(checks, check{r, v.Name, port, live, v.Run, r.boundRun, pid, start})
			forwarded[v.Name] = s.forwardedFromLocked(r, live) != ""
		}
	}
	s.mu.Unlock()
	for _, ev := range findings {
		s.inform(ev)
	}

	if len(detections) > 0 {
		base := s.env.Get(ctx, cfg.OwnEnv, nil)
		// Files such as a new .envrc change which tool a restart would use.
		for _, d := range detections {
			if ctx.Err() != nil {
				break
			}
			key := shellenv.ToolKey(base, d.cfg, cfg)
			s.mu.Lock()
			if v, ok := s.snap.view(d.r.name); ok && s.recs[d.r.name] == d.r && v.Run == d.run && s.snap.Applied.Gen == gen &&
				(d.r.detected == nil || *d.r.detected != key) {
				d.r.detected = &key
				changed = true
			}
			s.mu.Unlock()
		}
	}
	for _, c := range checks {
		// A forwarded port answers from the other computer; nothing here holds it.
		listening := !forwarded[c.name] && ports.Listening(c.port)
		var owner *ports.Listener
		if !c.alive && listening {
			if knownExternal[c.name] != c.port || c.pid == 0 || c.start == "" || processToken(c.pid) != c.start {
				if l, ok := ports.Owner(ctx, c.port); ok {
					owner = &l
				} else {
					owner = &ports.Listener{Port: c.port}
				}
			}
		}
		if owner != nil && owner.PID != 0 {
			*owner = HostProcs().IdentifyOne(ctx, *owner)
		}
		var free bool
		s.mu.Lock()
		v, ok := s.snap.view(c.name)
		info := s.snap.Runs[v.Run]
		if ok && !v.Dropped && s.recs[c.name] == c.r && v.Run == c.run && c.r.boundRun == c.boundRun &&
			s.snap.Applied.Gen == gen && c.alive == (info.Phase == loop.Live) {
			r := c.r
			switch {
			case c.alive:
				changed = changed || r.listening != listening
				r.listening = listening
			case !listening:
				if r.external != nil {
					r.external = nil
					changed = true
				}
				free = v.Status == loop.Blocked
				delete(knownExternal, c.name)
			case owner != nil:
				changed = changed || r.external == nil || !r.external.Same(*owner)
				r.external = owner
				knownExternal[c.name] = c.port
			}
		}
		s.mu.Unlock()
		if free {
			s.inform(loop.PortFree{Name: c.name})
		}
	}
	if changed {
		s.changes.Notify()
	}
	if s.exposureDue(usage, now) {
		s.checkExposure(ctx, table, now)
	}
}
