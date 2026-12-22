package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/padmk/portside/internal/logbuf"
	"github.com/padmk/portside/internal/ports"
	"github.com/padmk/portside/internal/procgroup"
	"github.com/padmk/portside/internal/shim"
	"github.com/padmk/portside/internal/supervisor/host"
	"github.com/padmk/portside/internal/supervisor/loop"
)

// readinessNoteDelay is how long a run starts before a check that finds
// it not ready says why; listenerLossDelay how long a running server goes
// unanswered before clients see it unready.
const (
	readinessNoteDelay = 10 * time.Second
	listenerLossDelay  = 4 * time.Second
)

// Readiness is checked every startingProbe until a server is running, then
// every runningProbe, which still reports a lost listener soon after
// listenerLossDelay.
const (
	startingProbe = 400 * time.Millisecond
	runningProbe  = time.Second
)

// readyLogTimeout bounds a run's wait for its ready_log line, counted from
// its start: after it the process keeps running but stays unready with a
// note and satisfies no dependent; a matching line that comes later does
// not count.
const readyLogTimeout = 2 * time.Minute

// readyLogTimeoutNote is the note of a run whose wait for a line matching
// pattern expired.
func readyLogTimeoutNote(pattern string) string {
	return fmt.Sprintf("no line matching %s within %dm", pattern, readyLogTimeout/time.Minute)
}

func loopbackHost(host string) string {
	if host == "" {
		return "127.0.0.1"
	}
	return host
}

// healthClient asks a server's health path over a connection of its own: one
// kept open would hold up a server that waits for its connections to end.
var healthClient = http.Client{
	Timeout:   2 * time.Second,
	Transport: &http.Transport{DisableKeepAlives: true, DialContext: (&net.Dialer{Timeout: probeDial}).DialContext},
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

// probeDial bounds connecting to a loopback address.
const probeDial = 250 * time.Millisecond

// probeReady returns the responding loopback address and a readiness failure,
// if any. A health failure can still have a live TCP listener. It makes one
// connection to each address it tries.
func probeReady(ctx context.Context, port int, health string) (host, reason string) {
	reason = fmt.Sprintf("waiting for port %d", port)
	for _, candidate := range []string{"127.0.0.1", "::1"} {
		addr := net.JoinHostPort(candidate, strconv.Itoa(port))
		if health == "" {
			d := net.Dialer{Timeout: probeDial}
			c, err := d.DialContext(ctx, "tcp", addr)
			if err != nil {
				continue
			}
			c.Close()
			return candidate, ""
		}
		path := "/" + strings.TrimLeft(health, "/")
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+path, http.NoBody)
		if err != nil {
			return host, "health " + path + " is not a valid path"
		}
		resp, err := healthClient.Do(req)
		var op *net.OpError
		if errors.As(err, &op) && op.Op == "dial" {
			continue
		}
		host = candidate
		if err != nil {
			reason = "health " + path + " is not responding"
			continue
		}
		resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 400 {
			return candidate, ""
		}
		reason = fmt.Sprintf("health %s answers %d", path, resp.StatusCode)
	}
	return host, reason
}

// watchRunLocked starts the watcher of the held run id: it reads the
// time its child started and, for a server, checks its readiness until
// the run is gone (see watchRun).
func (s *Supervisor) watchRunLocked(id loop.RunID, info host.RunInfo) {
	ctx, cancel := context.WithCancel(context.Background())
	s.watches[id] = &runWatch{stop: cancel}
	def := s.watchDefLocked(id, info)
	go s.watchRun(ctx, id, def)
}

// watchDef is what a run's readiness checks read of its definition.
type watchDef struct {
	server, health, readyLog string
	port                     int
	readyAfter               time.Duration
	task                     bool
}

// watchDefLocked is the definition the run started with, else its
// record's with the run's port.
func (s *Supervisor) watchDefLocked(id loop.RunID, info host.RunInfo) watchDef {
	def := watchDef{server: info.Server, port: info.Port}
	sv := s.metaLocked(id)
	switch {
	case sv != nil:
		d := sv.Def
		def.health, def.readyLog, def.readyAfter, def.task = d.Health, d.ReadyLog, d.ReadyAfter, d.Oneshot
	case s.recs[info.Server] != nil:
		d := s.recs[info.Server].cfg
		def.health, def.readyLog, def.readyAfter, def.task = d.Health, d.ReadyLog, d.ReadyAfter, d.Oneshot
	}
	return def
}

// readChild reads the run's child.json, waiting for it until ctx ends.
func (s *Supervisor) readChild(ctx context.Context, id loop.RunID) (shim.Child, bool) {
	path := filepath.Join(s.h.Dir(id), shim.ChildFile)
	for {
		var child shim.Child
		if data, err := os.ReadFile(path); err == nil && json.Unmarshal(data, &child) == nil {
			return child, true
		}
		select {
		case <-ctx.Done():
			return shim.Child{}, false
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// watchRun is the watcher of one run. It records when the run's child
// started; for a server it checks the run's readiness every
// startingProbe, then every runningProbe once it is ready, and reports
// each check to the loop: ready when the port and health path answer (or
// the server has no port), its ready_log line was seen within
// readyLogTimeout, and ready_after has passed since its start. Why not is
// said once the run started readinessNoteDelay ago, or at once for a run
// that was ready. It also keeps the listener metadata clients show.
func (s *Supervisor) watchRun(ctx context.Context, id loop.RunID, def watchDef) {
	child, ok := s.readChild(ctx, id)
	if !ok {
		return
	}
	started := child.At
	s.mu.Lock()
	if w := s.watches[id]; w != nil {
		w.started = started
	}
	s.mu.Unlock()
	if def.task {
		return
	}
	wake := make(chan struct{}, 1)
	var matched atomic.Bool
	logReason := ""
	if def.readyLog != "" {
		logReason = "waiting for a line matching " + def.readyLog
		re, err := regexp.Compile(def.readyLog) // checked when the config loaded
		if err == nil {
			deadline := started.Add(readyLogTimeout)
			err = s.h.WatchReady(time.Now().Add(requestWait), id, readyLineMatch(re), func() {
				if time.Now().Before(deadline) {
					matched.Store(true)
					select {
					case wake <- struct{}{}:
					default:
					}
				}
			})
		}
		if err != nil {
			logReason = err.Error()
		}
	}
	after := def.readyAfter
	if def.port == 0 && after == 0 {
		after = 1500 * time.Millisecond
	}
	every := startingProbe
	tick := time.NewTicker(every)
	defer tick.Stop()
	var lastPorts time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-wake:
		}
		now := time.Now()
		ready, reason, host := true, "", ""
		if def.port > 0 {
			host, reason = probeReady(ctx, def.port, def.health)
			ready = host != "" && reason == ""
		}
		var listen []int
		inspected := false
		elapsed := now.Sub(started)
		if elapsed >= readinessNoteDelay && now.Sub(lastPorts) >= 5*time.Second && (reason != "" || host == "" && def.port > 0) {
			lastPorts, inspected = now, true
			s.mu.Lock()
			pgid := s.snap.Runs[id].PGID
			s.mu.Unlock()
			listen = listenersOf(ctx, pgid, def.port)
		}
		if s.latched(id) {
			// The loop latched the run ready: its line was matched when the
			// ready marker was written, possibly by an earlier daemon whose
			// scan this one cannot repeat (the line is old).
			matched.Store(true)
		}
		switch {
		case def.readyLog == "" || matched.Load():
		case now.After(started.Add(readyLogTimeout)):
			ready, reason = false, readyLogTimeoutNote(def.readyLog)
		default:
			ready = false
			if reason == "" {
				reason = logReason
			}
		}
		if elapsed < after {
			ready = false
		}
		if ready && def.port == 0 {
			// Nothing answers for a server without a port: its group must
			// still have a live member, which the loop may not have heard
			// about yet when the run just ended.
			if live, err := procgroup.Live(child.PGID); err == nil && !live {
				continue
			}
		}
		ev, wasReady := s.recordReadiness(id, def, probeResult{ready: ready, reason: reason, host: host, listen: listen, inspected: inspected}, started, now) //nolint:contextcheck // an on_recover hook outlives the probe that saw the recovery
		if ctx.Err() != nil {
			return
		}
		s.inform(ev)
		if next := map[bool]time.Duration{false: startingProbe, true: runningProbe}[ready || wasReady]; next != every {
			every = next
			tick.Reset(every)
		}
	}
}

// readyLineMatch reports whether a raw line of output, terminal codes and
// carriage returns included, is the ready_log line re matches.
func readyLineMatch(re *regexp.Regexp) func(line string) bool {
	return func(line string) bool { return re.MatchString(logbuf.PlainLine(line)) }
}

// probeResult is what one readiness check found: the answer and why not, the
// loopback address that answered, and the other ports the run's
// processes listen on when they were inspected.
type probeResult struct {
	ready     bool
	reason    string
	host      string
	listen    []int
	inspected bool
}

// latched says the loop has latched run id ready (its ready marker exists).
func (s *Supervisor) latched(id loop.RunID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snap.Runs[id].Ready
}

// recordReadiness records what one check of run id found and returns the
// event that reports it, and whether the run was ready.
func (s *Supervisor) recordReadiness(id loop.RunID, def watchDef, c probeResult, started, now time.Time) (loop.Readiness, bool) {
	ready, reason, host := c.ready, c.reason, c.host
	s.mu.Lock()
	defer s.mu.Unlock()
	info := s.snap.Runs[id]
	v, _ := s.snap.View(def.server)
	r := s.recs[def.server]
	wasReady := info.Ready && v.Run == id && !v.Dropped
	if r != nil && v.Run == id && !v.Dropped {
		old := [3]any{r.listening, r.listenHost, len(r.listenPorts)}
		r.listening = host != "" && def.port > 0
		if host != "" {
			r.listenHost = host
		}
		switch {
		case ready:
			r.missingSince, r.listenPorts = time.Time{}, nil
			if v.Hooks.Incident == eventUnready {
				s.reportReadyLocked(r, v)
			}
		case wasReady:
			if r.missingSince.IsZero() {
				r.missingSince = now
			}
			s.unreadyLocked(r, v, started, now)
		case c.inspected:
			r.listenPorts = c.listen
		}
		if old != [3]any{r.listening, r.listenHost, len(r.listenPorts)} {
			s.changedLocked()
		}
	}
	ev := loop.Readiness{Run: id, Ready: ready}
	switch {
	case ready:
	case wasReady:
		ev.Reason = reason
		if strings.HasPrefix(reason, "waiting for port ") || reason == "" {
			ev.Reason = fmt.Sprintf("not listening on :%d", def.port)
		}
	case now.Sub(started) >= readinessNoteDelay:
		ev.Reason = reason
		if r != nil && len(r.listenPorts) > 0 && strings.HasPrefix(reason, "waiting for port ") {
			ps := make([]string, len(r.listenPorts))
			for i, port := range r.listenPorts {
				ps[i] = strconv.Itoa(port)
			}
			ev.Reason = fmt.Sprintf("listening on %s, not %d: does the command use {PORT}?", strings.Join(ps, ", "), def.port)
		}
	}
	return ev, wasReady
}

// listenersOf returns the ports other than port that the process tree of
// pid listens on, sorted.
func listenersOf(ctx context.Context, pid, port int) []int {
	if pid <= 1 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	table := sampleProcesses(ctx)
	var out []int
	for _, l := range ports.Sockets(ctx) {
		if inProcessTree(table, l.PID, pid) && l.Port != port && !slices.Contains(out, l.Port) {
			out = append(out, l.Port)
		}
	}
	slices.Sort(out)
	return out
}

// ReadyTimeout is how long ensure and restart wait for readiness when the
// caller gives no timeout.
const ReadyTimeout = 90 * time.Second

// ActiveAddress is the loopback endpoint used for health, links and proxying.
func (s *Supervisor) ActiveAddress(name string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, _, run, info := s.liveRunLocked(name)
	if r == nil {
		return "", false
	}
	port := r.cfg.Port
	if run != "" {
		port = info.Port
	}
	if port <= 0 {
		return "", false
	}
	return net.JoinHostPort(loopbackHost(r.listenHost), strconv.Itoa(port)), true
}
