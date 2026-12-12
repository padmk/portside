package supervisor

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/padmk/portside/internal/ports"
)

const readinessNoteDelay = 10 * time.Second
const listenerLossDelay = 4 * time.Second

func loopbackHost(host string) string {
	if host == "" {
		return "127.0.0.1"
	}
	return host
}

// probeReady returns the responding loopback address and a readiness failure,
// if any. A health failure can still have a live TCP listener.
func probeReady(port int, health string) (host, reason string) {
	reason = fmt.Sprintf("waiting for port %d", port)
	for _, candidate := range []string{"127.0.0.1", "::1"} {
		addr := net.JoinHostPort(candidate, strconv.Itoa(port))
		c, err := net.DialTimeout("tcp", addr, 250*time.Millisecond)
		if err != nil {
			continue
		}
		c.Close()
		host = candidate
		if health == "" {
			return candidate, ""
		}
		path := "/" + strings.TrimLeft(health, "/")
		client := http.Client{Timeout: 2 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}}
		resp, err := client.Get("http://" + addr + path)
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

// Readiness is probed every startingProbe until a server is running, then
// every runningProbe, which still reports a lost listener soon after
// listenerLossDelay.
const (
	startingProbe = 400 * time.Millisecond
	runningProbe  = time.Second
)

// watchReady keeps readiness current while tolerating short hot reload gaps.
func (s *Supervisor) watchReady(_ string, p *proc, gen int) {
	s.mu.Lock()
	task := p.gen == gen && p.running.Oneshot
	s.mu.Unlock()
	if task {
		return // a task is never ready while it runs: it is done when it exits with code 0
	}
	every := startingProbe
	tick := time.NewTicker(every)
	defer tick.Stop()
	var lastPorts time.Time
	for range tick.C {
		s.mu.Lock()
		if p.gen != gen || (p.status() != Starting && p.status() != Running) || p.live() == nil {
			s.mu.Unlock()
			return
		}
		port, health, started, pid := p.running.Port, p.running.Health, p.startedAt, p.livePID()
		readyLog := ""
		if p.status() == Starting && !p.logReady.Load() {
			readyLog = p.running.ReadyLog
		}
		after := p.running.ReadyAfter
		if port == 0 && after == 0 {
			after = 1500 * time.Millisecond
		}
		next := startingProbe
		if p.status() == Running {
			next = runningProbe
		}
		s.mu.Unlock()
		if next != every {
			every = next
			tick.Reset(every)
		}

		host, reason := "", ""
		ready := true
		if port > 0 {
			host, reason = probeReady(port, health)
			ready = host != "" && reason == ""
		}
		if readyLog != "" {
			ready = false
			switch {
			case readyLogExpired(started, time.Now()):
				reason = readyLogTimeoutNote(readyLog)
			case reason == "":
				reason = "waiting for a line matching " + readyLog
			}
		}
		if time.Since(started) < after {
			ready = false
		}
		var listenPorts []int
		inspect := !ready && time.Since(started) >= readinessNoteDelay && time.Since(lastPorts) >= 5*time.Second
		if inspect {
			lastPorts = time.Now()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			table := sampleProcesses(ctx)
			for _, l := range ports.List(ctx) {
				if inProcessTree(table, l.PID, pid) && l.Port != port && !slices.Contains(listenPorts, l.Port) {
					listenPorts = append(listenPorts, l.Port)
				}
			}
			cancel()
			slices.Sort(listenPorts)
		}
		s.mu.Lock()
		if p.gen == gen && p.live() != nil && (p.status() == Starting || p.status() == Running) {
			s.updateReadinessLocked(p, ready, host, reason, listenPorts, inspect, time.Now())
		}
		s.mu.Unlock()
	}
}

func inProcessTree(table map[int]procSample, pid, root int) bool {
	for hops := 0; pid > 1 && hops < 64; hops++ {
		if pid == root {
			return true
		}
		p, ok := table[pid]
		if !ok {
			return false
		}
		pid = p.ppid
	}
	return false
}

func (s *Supervisor) updateReadinessLocked(p *proc, ready bool, host, reason string, listenPorts []int, inspect bool, now time.Time) {
	if p.next() != nil {
		return // the run ended and the next one is on its way: nothing of it is news
	}
	oldNote, oldStatus, oldListening, oldHost := p.note, p.status(), p.listening, p.listenHost
	p.listening = host != "" && p.running.Port > 0
	if host != "" {
		p.listenHost = host
	}
	if ready {
		p.missingSince = time.Time{}
		p.note = ""
		p.listenPorts = nil
		if p.status() == Starting {
			s.transitionLocked(p, evReady{})
			p.readyAt = now
			s.requestExposureLocked()
		}
		s.readyLocked(p, now)
	} else {
		if inspect {
			p.listenPorts = listenPorts
		}
		if p.status() == Running {
			if p.missingSince.IsZero() {
				p.missingSince = now
			}
			if now.Sub(p.missingSince) >= listenerLossDelay {
				p.note = reason
				if strings.HasPrefix(reason, "waiting for port ") {
					p.note = fmt.Sprintf("not listening on :%d", p.running.Port)
				}
			}
			s.unreadyLocked(p, now)
		} else if now.Sub(p.startedAt) >= readinessNoteDelay {
			p.note = reason
			if len(p.listenPorts) > 0 && strings.HasPrefix(reason, "waiting for port ") {
				ps := make([]string, len(p.listenPorts))
				for i, port := range p.listenPorts {
					ps[i] = strconv.Itoa(port)
				}
				p.note = fmt.Sprintf("listening on %s, not %d: does the command use {PORT}?", strings.Join(ps, ", "), p.running.Port)
			}
		}
	}
	if oldNote != p.note || oldStatus != p.status() || oldListening != p.listening || oldHost != p.listenHost || inspect {
		s.changedLocked()
	}
}

// ReadyTimeout is how long ensure and restart wait for readiness when the
// caller gives no timeout.
const ReadyTimeout = 90 * time.Second

// WaitReady waits until name is ready: a server running and answering,
// checked live also for one already marked running, or a task (oneshot)
// done in a run that ended at or after since (see taskStateLocked). A
// server or task that ended or could not start fails with a *waitFailure.
func (s *Supervisor) WaitReady(ctx context.Context, name string, since time.Time, timeout time.Duration) error {
	return s.waitReady(ctx, func() *proc { return s.procs[name] }, name, since, timeout, readyWait{})
}

// readyWait is how a start waits for a prerequisite. patient keeps
// waiting through any state until the deadline (an automatic restart
// waits for a prerequisite to come back rather than failing at once), and
// still, checked under s.mu, ends the wait with errStartWithdrawn once it
// reports false (the start waiting was stopped or replaced). once checks
// once and returns errNotReady instead of waiting.
type readyWait struct {
	patient bool
	still   func() bool
	once    bool
}

// errNotReady is a check made once (readyWait.once) that found the server
// not ready yet.
var errNotReady = errors.New("not ready yet")

// errStartWithdrawn ends a wait for a prerequisite whose start was stopped
// or replaced: what replaced it stands.
var errStartWithdrawn = errors.New("the start was withdrawn")

// configuredAs returns a lookup of p while it is in the config, under
// whatever name it has.
func (s *Supervisor) configuredAs(p *proc) func() *proc {
	return func() *proc {
		if s.procs[p.cfg.Name] == p && !p.removed {
			return p
		}
		return nil
	}
}

// readyLastSeenLocked reports whether p was ready when last seen, for a
// start that needs it since: a task whose run since then succeeded, or a
// server running whose listener was not lost at its latest check
// (missingSince). It is what waitReady finds without its live probe of a
// server's port, which updates missingSince: the readiness a start checks
// under the lock that launches its process, right after its wait.
func readyLastSeenLocked(p *proc, since time.Time) bool {
	if p.cfg.Oneshot {
		return taskStateLocked(p, since) == taskDone
	}
	return p.status() == Running && p.missingSince.IsZero()
}

// waitReady is WaitReady for the server lookup finds under s.mu, known as
// name until then, waiting as how says. The deadline is a timer of s.sys.
func (s *Supervisor) waitReady(ctx context.Context, lookup func() *proc, name string, since time.Time, timeout time.Duration, how readyWait) error {
	ch := s.Subscribe()
	defer s.Unsubscribe(ch)
	var deadline <-chan time.Time
	if !how.once {
		deadline = s.sys.after(timeout)
	}
	poll := time.NewTicker(time.Second)
	defer poll.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		s.mu.Lock()
		p := lookup()
		ok := p != nil
		if ok {
			name = p.cfg.Name
		}
		var st Status
		var note string
		var wanted, task bool
		var port, gen int
		var health string
		var tail []string
		var progress taskState
		withdrawn := how.still != nil && !how.still()
		if ok {
			st, note, wanted, port, health, gen = p.status(), p.note, p.wanted(), p.running.Port, p.running.Health, p.gen
			if st == Crashed || st == Exited {
				tail = p.logs.Tail(5, 240)
			}
			if task = p.cfg.Oneshot; task {
				progress = taskStateLocked(p, since)
			}
		}
		s.mu.Unlock()
		switch {
		case withdrawn:
			return errStartWithdrawn
		case !ok:
			return fmt.Errorf("unknown server %q", name)
		case task && progress == taskDone:
			return nil
		case task && progress == taskFailed && !how.patient:
			return &waitFailure{name: name, reason: cmp.Or(note, string(st)), tail: tail}
		case task:
		case st == Running:
			if port == 0 {
				return nil
			}
			host, reason := probeReady(port, health)
			s.mu.Lock()
			current := p.gen == gen && p.status() == Running
			if current {
				s.updateReadinessLocked(p, host != "" && reason == "", host, reason, nil, false, time.Now())
			}
			s.mu.Unlock()
			if !current {
				continue
			}
			if reason == "" {
				return nil
			}
			if strings.HasPrefix(reason, "waiting for port ") {
				reason = fmt.Sprintf("not listening on :%d", port)
			}
			if !how.patient {
				return fmt.Errorf("%s: %s", name, reason)
			}
			note = reason
		case how.patient:
		case st == Stopped && wanted:
		case st == Crashed, st == Exited, st == Blocked, st == Stopped:
			return &waitFailure{name: name, reason: cmp.Or(note, string(st)), tail: tail}
		}
		if how.once {
			return errNotReady
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline:
			switch {
			case how.patient && st != Starting && st != Running && st != Stopping:
				// Down: say so, with why when the note tells.
				note = strings.TrimSuffix(string(st)+": "+note, ": ")
			case note != "":
			case task:
				note = "still running"
			default:
				note = "waiting for readiness"
			}
			return fmt.Errorf("%s: not ready after %s: %s", name, timeout, note)
		case <-ch:
		case <-poll.C:
		}
	}
}

// waitFailure is why WaitReady gave up on a server that ended or could not
// start: its note, else its status, and the last lines of its output when
// it exited.
type waitFailure struct {
	name, reason string
	tail         []string
}

func (f *waitFailure) Error() string {
	msg := f.reason
	if len(f.tail) > 0 {
		msg += "\n" + strings.Join(f.tail, "\n")
	}
	return fmt.Sprintf("%s: %s", f.name, strings.TrimSpace(msg))
}

// ActiveAddress is the loopback endpoint used for health, links and proxying.
func (s *Supervisor) ActiveAddress(name string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.procs[name]
	if !ok {
		return "", false
	}
	port := p.cfg.Port
	if p.live() != nil {
		port = p.running.Port
	}
	if port <= 0 {
		return "", false
	}
	return net.JoinHostPort(loopbackHost(p.listenHost), strconv.Itoa(port)), true
}
