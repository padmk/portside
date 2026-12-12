package supervisor

import (
	"cmp"
	"errors"
	"strings"
	"sync"
	"time"
)

// Restart stops a server (if running) and starts it again, as
// RestartTogether does for one.
func (s *Supervisor) Restart(name string, opt StartOptions) error {
	return s.RestartTogether([]string{name}, opt)[0]
}

// RestartTogether restarts names as one: it stops those that run, and once
// every stop has ended it starts them in dependency order, so a dependent
// never comes up against a dependency about to go down. From the restart
// to its start each server is restarting in its phase: stopping with its
// start to follow (View.StartFollows), then, its run ended, starting and
// waiting for the others' stops. It stays wanted and offers Stop
// throughout; a Stop cancels its start, and a Start meanwhile is the start.
// It returns the error of each name, nil for none; a name given twice is
// restarted once.
func (s *Supervisor) RestartTogether(names []string, opt StartOptions) []error {
	// One stop per server: a second one would leave the first's stop stale,
	// and its start waiting for a launch that never comes.
	idx := map[string]int{}
	var unique []string
	for _, n := range names {
		if _, ok := idx[n]; !ok {
			idx[n] = len(unique)
			unique = append(unique, n)
		}
	}
	errs := make([]error, len(unique))
	stops := make([]restartStop, len(unique))
	var wg sync.WaitGroup
	for i, n := range unique {
		wg.Go(func() { stops[i], errs[i] = s.stop(n, true) })
	}
	wg.Wait()
	// The stops settle tasks after a request time taken before them, which
	// would make the starts count a stop as this request's run.
	if !opt.Since.IsZero() {
		opt.Since = time.Now()
	}
	for _, n := range s.Config().WithDeps(unique) {
		if i, ok := idx[n]; ok && errs[i] == nil {
			errs[i] = s.startRestart(stops[i], opt)
		}
	}
	out := make([]error, len(names))
	for i, n := range names {
		out[i] = errs[idx[n]]
	}
	return out
}

// startRestart launches the start of the restart whose stop was st, while
// the server still waits for it: a Stop or a start since replaced it, and
// what they asked for stands. The start holds the server itself, so a
// rename meanwhile does not end it.
func (s *Supervisor) startRestart(st restartStop, opt StartOptions) error {
	p := st.p
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		return errors.New("the daemon is shutting down")
	}
	if p.startSeq != st.seq || p.removed || s.procs[p.cfg.Name] != p {
		s.mu.Unlock()
		return nil
	}
	opt.trigger = cmp.Or(opt.trigger, triggerStart)
	p.retries = 0
	if p.live() != nil {
		// The stop returns once wait has recorded the end, so this is not
		// expected; should the run still be ending, the start follows it.
		s.transitionLocked(p, evRequest{req: startRequest{trigger: opt.trigger, at: opt.Since}})
		s.mu.Unlock()
		return nil
	}
	if !p.startingWith(st.seq) {
		s.mu.Unlock()
		return nil
	}
	deps := s.depsLocked(p)
	s.mu.Unlock()
	return s.launch(p, deps, opt, st.seq)
}

// scheduleRestartLocked restarts p at the time at, an automatic restart
// after a crash that continues its round of restarts. A start or stop
// meanwhile cancels it.
func (s *Supervisor) scheduleRestartLocked(p *proc, now, at time.Time) {
	s.transitionLocked(p, evPending{kind: pendingRestart, now: now, at: at})
}

// pendingNoteLocked ends p's note with when its pending restart at the time
// at happens, and returns how long that is from now.
func pendingNoteLocked(p *proc, now, at time.Time) time.Duration {
	left := max(at.Sub(now), 0)
	if left > time.Second {
		left = left.Round(time.Second)
	}
	p.note, _, _ = strings.Cut(p.note, restartingNote)
	p.note += restartingNote + left.String()
	return left
}

// afterLocked calls f under the lock after d, then runs what f returns once
// the lock is released. While an upgrade in place is under way, f waits for
// it to replace this process or fail, so a failed upgrade keeps a pending
// restart.
func (s *Supervisor) afterLocked(d time.Duration, f func() func()) {
	s.sys.afterFunc(d, func() {
		s.mu.Lock()
		if s.closing && s.handoff {
			s.mu.Unlock()
			s.afterLocked(time.Second, f)
			return
		}
		next := f()
		s.mu.Unlock()
		if next != nil {
			next()
		}
	})
}

// retryLocked starts p again after its retry_after, with a fresh round of
// automatic restarts, when it is down for good although its restart policy
// would keep it running; it reports whether a retry is due. A start or stop
// meanwhile cancels it.
func (s *Supervisor) retryLocked(p *proc) bool {
	// During an upgrade in place the retry waits for it to end (afterLocked):
	// a failed upgrade must keep it.
	if !p.cfg.RetriesAfterGivingUp() || p.removed || (s.closing && !s.handoff) {
		return false
	}
	now := s.now()
	s.scheduleRetryLocked(p, now, now.Add(p.cfg.RetryAfter))
	return true
}

// scheduleRetryLocked starts p again at the time at, with a fresh round of
// automatic restarts. A start or stop meanwhile cancels it, and so does a
// config that no longer asks for retries.
func (s *Supervisor) scheduleRetryLocked(p *proc, now, at time.Time) {
	s.transitionLocked(p, evPending{kind: pendingRetry, now: now, at: at})
}

// pendingStart is an automatic start of a server that is down: a restart
// after a crash, which continues its round of restarts, or a retry after
// retry_after, which begins a new round.
type pendingStart struct {
	kind pendingKind
	at   time.Time
}

type pendingKind int

const (
	pendingRestart pendingKind = iota + 1
	pendingRetry
)

// restartingNote starts the part of a note that announces an automatic restart.
const restartingNote = ", restarting in "
