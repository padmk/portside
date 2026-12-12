package supervisor

import (
	"cmp"
	"fmt"
	"strings"
	"time"

	"github.com/padmk/portside/internal/config"
)

// This file holds the transitions of a server's phase (phase.go): the only
// code that assigns proc.ph, which tools/lintcheck enforces. Every change
// goes through transitionLocked under s.mu; what must happen outside the
// lock (launching a start, ending a process group) comes back as effects
// for runEffects.
//
//	from      event            to
//	idle      evRequest        starting
//	starting  evRequest        starting (the newer request)
//	running   evRequest        running, with next when the run is ending
//	idle      evStop           idle (stopped), or starting for a restart
//	starting  evStop           idle (stopped), or starting for a restart
//	running   evStop           running, stopping (effTerminate)
//	starting  evLaunched       running
//	starting  evLaunchFailed   idle (blocked or crashed)
//	running   evExited         running, ended
//	running   evReady          running, ready
//	running   evOverMemory     running, stopping (effTerminate)
//	running   evRestartRun     running, stopping with next (effTerminate)
//	running   evEnded          idle, a restart pending, starting
//	                           with next (effLaunch), or starting for a
//	                           restart's start (startRestart launches it)
//	idle      evPending        idle, a restart pending
//	idle      evPendingDue     starting (effLaunch)
//	idle      evCancelPending  idle
//	idle      evSettle         idle with another status
//	running   evGroupSurvived  running, stopping with no start to follow
//	starting  evGroupSurvived  idle (crashed)
//	idle      evGroupSurvived  idle, no restart pending
//	any       evAdopt          running
//
// Any other pair leaves the phase as it is.

type event interface{ isEvent() }

// evRequest is a start asked for. after says the live process ended on its
// own (see startAfterRunLocked), so the start follows its run.
type evRequest struct {
	req   startRequest
	after bool
}

// evStop is a Stop, or the daemon's shutdown; restart marks a restart's
// stop, after which the server waits in the starting phase for the
// restart's start.
type evStop struct{ restart bool }

// evLaunched is the process of the start under way, started.
type evLaunched struct{ run *run }

// evLaunchFailed is a start that failed before or as it launched: the
// port is taken (Blocked), or a dependency, the directory or the launch
// failed (Crashed), with the note that says why.
type evLaunchFailed struct {
	status Status
	note   string
}

// evExited is wait's record of the live leader's end at the time at, made
// before it reaps the leader.
type evExited struct{ at time.Time }

// evReady is the live process seen ready.
type evReady struct{}

// evEnded is wait's record of the end of the live run, with the leader's
// exit code and how long it ran.
type evEnded struct {
	code   int
	uptime time.Duration
}

// evOverMemory is a usage sample over memory_limit, with the note the
// stop carries.
type evOverMemory struct{ note string }

// evRestartRun is a restart of the live run for changed files: it stops,
// and req starts it again.
type evRestartRun struct{ req startRequest }

// evPending makes an automatic restart of a down server due at at.
type evPending struct{ now, at time.Time }

// evPendingDue is the timer of the pending start pd.
type evPendingDue struct{ pd *pendingStart }

// evCancelPending drops a pending automatic start.
type evCancelPending struct{}

// evSettle gives a down server another status: one the previous daemon
// saved, one an upgrade in place found, or stopped once the port a
// blocked server waited for is free.
type evSettle struct{ status Status }

// evGroupSurvived is p's process group pgid still present after an end
// (a stop's, or that of the members its leader left) gave up after
// SIGKILL: nothing starts next to it, so a start to follow, one under way
// and an automatic restart are dropped, and the note names the group.
type evGroupSurvived struct{ pgid int }

// evAdopt is a live process taken over from the daemon this one replaced,
// with the start asked for after its run, if any.
type evAdopt struct {
	run   *run
	ready bool
	next  *startRequest
}

func (evRequest) isEvent()       {}
func (evStop) isEvent()          {}
func (evLaunched) isEvent()      {}
func (evLaunchFailed) isEvent()  {}
func (evExited) isEvent()        {}
func (evReady) isEvent()         {}
func (evEnded) isEvent()         {}
func (evOverMemory) isEvent()    {}
func (evRestartRun) isEvent()    {}
func (evPending) isEvent()       {}
func (evPendingDue) isEvent()    {}
func (evCancelPending) isEvent() {}
func (evSettle) isEvent()        {}
func (evGroupSurvived) isEvent() {}
func (evAdopt) isEvent()         {}

type effect interface{ isEffect() }

// effLaunch launches the start under way with token through launch, which
// waits for deps first.
type effLaunch struct {
	p     *proc
	deps  []*proc
	opt   StartOptions
	token int
}

// effTerminate ends p's process group pid the way Stop does and then
// closes ending.
type effTerminate struct {
	p      *proc
	pid    int
	done   chan struct{}
	grace  time.Duration
	ending chan struct{}
}

func (effLaunch) isEffect()    {}
func (effTerminate) isEffect() {}

// runEffects carries out effects; the caller does not hold s.mu. It
// returns the first group an effTerminate left present after SIGKILL,
// which it records (evGroupSurvived) before closing the end.
func (s *Supervisor) runEffects(effs []effect) error {
	var first error
	for _, e := range effs {
		switch e := e.(type) {
		case effLaunch:
			_ = s.launch(e.p, e.deps, e.opt, e.token)
		case effTerminate:
			if err := terminate(s.sys, e.pid, e.done, e.grace); err != nil {
				s.mu.Lock()
				// Checked again under the lock: a group that ended since
				// is no longer one to report.
				if s.sys.signalGroup(e.pid, 0) == nil {
					s.transitionLocked(e.p, evGroupSurvived{pgid: e.pid})
					if first == nil {
						first = err
					}
				}
				s.mu.Unlock()
			}
			s.endEnding(e.ending)
		}
	}
	return first
}

// transitionLocked applies ev to p's phase and returns what the caller
// runs once it has released s.mu.
func (s *Supervisor) transitionLocked(p *proc, ev event) []effect {
	if p.ph == nil {
		p.ph = idle{status: Stopped} // a server just configured
	}
	switch ev := ev.(type) {
	case evRequest:
		s.requestLocked(p, ev)
	case evStop:
		return s.stopLocked(p, ev.restart)
	case evLaunched:
		if _, ok := p.ph.(starting); ok {
			p.ph = running{run: ev.run}
		}
	case evLaunchFailed:
		s.launchFailedLocked(p, ev)
	case evExited:
		if ph, ok := p.ph.(running); ok {
			ph.ended = ev.at
			p.ph = ph
		}
	case evReady:
		if ph, ok := p.ph.(running); ok && !ph.ready {
			ph.ready = true
			p.ph = ph
		}
	case evEnded:
		return s.endedLocked(p, ev)
	case evOverMemory:
		return s.overMemoryStopLocked(p, ev)
	case evRestartRun:
		return s.restartRunLocked(p, ev)
	case evPending:
		s.pendLocked(p, ev)
	case evPendingDue:
		return s.pendingDueLocked(p, ev)
	case evCancelPending:
		if ph, ok := p.ph.(idle); ok && ph.pending != nil {
			p.ph = idle{status: ph.status}
			p.note, _, _ = strings.Cut(p.note, restartingNote)
		}
	case evSettle:
		if _, ok := p.ph.(idle); ok {
			p.ph = idle{status: ev.status, pending: p.pending()}
		}
	case evGroupSurvived:
		s.groupSurvivedLocked(p, ev)
	case evAdopt:
		p.ph = running{run: ev.run, ready: ev.ready, next: ev.next}
	}
	return nil
}

// groupSurvivedLocked records p's group ev.pgid present after SIGKILL: the
// run stays stopping, without the start that was to follow it, a start
// under way fails, and a down server loses its automatic restart; the
// note names the group, and a later Stop tries again.
func (s *Supervisor) groupSurvivedLocked(p *proc, ev evGroupSurvived) {
	note := groupSurvivedError(ev).Error()
	switch ph := p.ph.(type) {
	case running:
		if ph.run.pid != ev.pgid || ph.stop == nil {
			return
		}
		st := *ph.stop
		st.restart = false
		ph.stop, ph.next = &st, nil
		p.ph = ph
		p.note = note
	case starting:
		s.launchFailedLocked(p, evLaunchFailed{status: Crashed, note: note})
		return
	case idle:
		p.ph = idle{status: ph.status}
		p.note = note
	}
	s.changedLocked()
	s.saveLocked()
}

// requestLocked records a start request: without a live process it is the
// start under way, replacing an earlier one; with one, it is the start
// after the run when the run is ending (stopped, over its memory_limit or
// ended on its own). A start of a run that goes on asks for nothing more.
func (s *Supervisor) requestLocked(p *proc, ev evRequest) {
	p.startSeq++
	req := ev.req
	if req.at.IsZero() {
		req.at = time.Now()
	}
	switch ph := p.ph.(type) {
	case idle, starting:
		p.ph = starting{req: req, token: p.startSeq}
	case running:
		if ev.after && ph.next == nil {
			// The ended run is not ready for anyone waiting: the next one
			// is on its way.
			p.note = ""
		}
		if ev.after || ph.next != nil || ph.stop != nil || (s.closing && !s.handoff) {
			ph.next = &req
			p.ph = ph
		}
	}
	s.changedLocked()
	s.saveLocked()
}

// stopLocked ends what p does: a start under way is dropped, and a live
// process group is ended (effTerminate) unless an end is already under
// way, which this stop then replaces (a stop for memory_limit loses its
// note and report). A group of the server that outlived SIGKILL without
// its leader (see ending.survived) is ended again. restart marks a
// restart's stop: without a
// live run the server waits in the starting phase for the restart's start
// at once, with one once the run has ended (endedLocked); a plain Stop
// leaves no start to follow.
func (s *Supervisor) stopLocked(p *proc, restart bool) []effect {
	p.startSeq++ // a start still in its preflight goes no further
	var effs []effect
	switch ph := p.ph.(type) {
	case idle:
		if ph.status != Stopped {
			p.note, p.settledAt = "", time.Now()
		}
		p.ph = idle{status: Stopped}
	case starting:
		p.note, p.settledAt = "", time.Now()
		p.ph = idle{status: Stopped}
	case running:
		ph.next = nil
		if ph.stop != nil && ph.stop.note != "" {
			p.note = "" // this stop replaces memory_limit's
		}
		ph.stop = &stopRequest{restart: restart}
		p.ph = ph
		if !s.groupStoppingLocked(p) {
			ending := s.beginEndingLocked(p, ph.run.pid, false)
			effs = append(effs, effTerminate{p: p, pid: ph.run.pid, done: ph.run.done, grace: p.running.Stop, ending: ending})
		}
	}
	if old := s.survivorLocked(p.cfg.Name); old != nil && p.live() == nil {
		pgid := s.endings[old].pgid
		if p.note == (groupSurvivedError{pgid: pgid}).Error() {
			p.note = "" // said again should the group outlive this end too
		}
		done := make(chan struct{})
		close(done) // its leader is gone
		ending := s.beginEndingLocked(p, pgid, false)
		effs = append(effs, effTerminate{p: p, pid: pgid, done: done, grace: p.cfg.Stop, ending: ending})
	}
	if restart && p.live() == nil && !s.startsRefusedLocked() {
		p.ph = starting{req: startRequest{trigger: triggerStart, at: time.Now()}, token: p.startSeq}
	}
	s.changedLocked()
	s.saveLocked()
	return effs
}

// launchFailedLocked records a start under way that failed: it is
// reported and stays down, since no process ran for the restart policy to
// follow.
func (s *Supervisor) launchFailedLocked(p *proc, ev evLaunchFailed) {
	if _, ok := p.ph.(starting); !ok {
		return
	}
	p.ph = idle{status: ev.status}
	p.note = ev.note
	p.settledAt = time.Now()
	s.reportCrashLocked(p, nil, 0)
	s.saveLocked()
	s.changedLocked()
}

// endedLocked decides what follows the end of p's live run, which wait
// has recorded: a start asked for meanwhile runs, a stop (also
// memory_limit's, which is reported) leaves it stopped, a task's code 0 is
// done, and an exit or crash follows the restart policy: an automatic
// restart, or crashed and reported once nothing restarts it or its round
// of restarts gave up.
func (s *Supervisor) endedLocked(p *proc, ev evEnded) []effect {
	ph, ok := p.ph.(running)
	if !ok {
		return nil
	}
	code, uptime := ev.code, ev.uptime
	stamp := p.exitedAt.Format("15:04:05")
	asked := s.requestedExitLocked(p)
	overMemory := ""
	if ph.stop != nil {
		overMemory = ph.stop.note
	}
	status := Stopped
	var restartIn time.Duration
	again, done, restarting := false, false, false
	switch {
	case asked:
		// Started again while it was stopping, with no Stop since.
		again = stopAskedLocked(p) && ph.next != nil && !p.removed && !s.closing
		// A restart's stop, with no Start or Stop since: its start is
		// startRestart's to launch.
		restarting = !again && stopAskedLocked(p) && ph.stop.restart && !p.removed && !s.closing
		if overMemory != "" && !again {
			// Whatever the exit code, also a task's: the limit stopped
			// it, and it stays stopped until a Start.
			p.note = overMemory
			fmt.Fprintf(p.logs, "\r\n\x1b[31m── %s  stopped: %s ──\x1b[0m\r\n", stamp, overMemory)
			s.reportCrashLocked(p, &code, uptime)
			s.notifyDownLocked(p, "stopped", fmt.Sprintf("Stopped after %s: %s", uptime.Round(time.Second), overMemory))
		} else {
			p.note = ""
			fmt.Fprintf(p.logs, "\r\n\x1b[2m── %s  stopped ──\x1b[0m\r\n", stamp)
		}
	case code == 0 && p.running.Oneshot:
		// Being done ends the task's crash streak, as readiness does for
		// a server.
		status, p.note, done = Exited, noteDone, true
		fmt.Fprintf(p.logs, "\r\n\x1b[2m── %s  done (code 0) ──\x1b[0m\r\n", stamp)
		p.doneAt = p.settledAt
	case code == 0:
		status, p.note = Exited, "exited on its own"
		fmt.Fprintf(p.logs, "\r\n\x1b[2m── %s  exited (code 0) ──\x1b[0m\r\n", stamp)
		if p.cfg.Restart == config.RestartAlways {
			if restartIn = s.backoffLocked(p, uptime); restartIn == 0 {
				// The round gave up on a server meant to keep running.
				status = Crashed
			}
		}
	default:
		status, p.note = Crashed, fmt.Sprintf("exited with code %d", code)
		fmt.Fprintf(p.logs, "\r\n\x1b[31m── %s  crashed (code %d) ──\x1b[0m\r\n", stamp, code)
		if p.cfg.Restart != config.RestartNo {
			restartIn = s.backoffLocked(p, uptime)
		}
	}
	if !again && !asked && ph.next != nil && !p.removed {
		// Started again after it ended on its own, while its last output
		// drained: run it now instead of what the exit alone would decide.
		// During an upgrade in place the launch waits for its end; the
		// next daemon starts the server, which stays wanted.
		p.note = ""
		p.retries = 0
		again = true
	}
	if again {
		// The start keeps the time it was asked for: a task it waits for
		// that ran since serves it (a bulk start shares that run).
		req := startRequest{trigger: triggerStart, at: time.Now()}
		if ph.next != nil {
			req = *ph.next
			req.trigger = cmp.Or(req.trigger, triggerStart)
			if req.at.IsZero() {
				req.at = time.Now() // handed over by a daemon that did not say when
			}
		}
		p.ph = starting{req: req, token: p.startSeq}
		opt := StartOptions{trigger: req.trigger, Since: req.at}
		return []effect{effLaunch{p: p, deps: s.depsLocked(p, opt), opt: opt, token: p.startSeq}}
	}
	if restarting {
		p.ph = starting{req: startRequest{trigger: triggerStart, at: time.Now()}, token: p.startSeq}
		return nil
	}
	p.ph = idle{status: status}
	if done {
		s.readyLocked(p, p.exitedAt)
	}
	if status != Crashed && status != Exited {
		return nil
	}
	switch {
	case restartIn > 0:
		now := s.now()
		s.pendLocked(p, evPending{now: now, at: now.Add(restartIn)})
	case status == Crashed:
		// Down for good: nothing restarts it, or its round gave up.
		s.reportCrashLocked(p, &code, uptime)
		s.notifyDownLocked(p, "crashed", fmt.Sprintf("Exited with code %d after %s", code, uptime.Round(time.Second)))
	}
	return nil
}

// notifyDownLocked shows a desktop notification that p went down for
// good, with msg, unless notify is off: what is "crashed", which a
// connected app announces itself from the state, or "stopped" for
// memory_limit, which apps do not announce, so the daemon always does.
func (s *Supervisor) notifyDownLocked(p *proc, what, msg string) {
	if s.cfg.Notify && s.notifier != nil && (s.desktopClients == 0 || what != "crashed") {
		name := p.cfg.Name
		go s.notifier(name+" "+what, msg)
	}
}

// overMemoryStopLocked stops p's live run for memory_limit, as Stop does but
// with the note that says why, unless it is already ending.
func (s *Supervisor) overMemoryStopLocked(p *proc, ev evOverMemory) []effect {
	ph, ok := p.ph.(running)
	if !ok || ph.stop != nil || s.groupStoppingLocked(p) {
		return nil
	}
	ph.stop = &stopRequest{note: ev.note}
	p.ph = ph
	p.note = ev.note
	ending := s.beginEndingLocked(p, ph.run.pid, false)
	return []effect{effTerminate{p: p, pid: ph.run.pid, done: ph.run.done, grace: p.running.Stop, ending: ending}}
}

// restartRunLocked stops p's live run with req as the start after it, so
// the server stays wanted throughout and nothing waiting for it sees it
// stopped; a stop asked for before the run ends wins.
func (s *Supervisor) restartRunLocked(p *proc, ev evRestartRun) []effect {
	ph, ok := p.ph.(running)
	if !ok || ph.stop != nil || s.groupStoppingLocked(p) {
		return nil
	}
	p.startSeq++
	req := ev.req
	if req.at.IsZero() {
		req.at = time.Now()
	}
	ph.stop = &stopRequest{}
	ph.next = &req
	p.ph = ph
	ending := s.beginEndingLocked(p, ph.run.pid, false)
	s.saveLocked()
	s.changedLocked()
	return []effect{effTerminate{p: p, pid: ph.run.pid, done: ph.run.done, grace: p.running.Stop, ending: ending}}
}

// pendLocked makes an automatic restart of p, which is down, due at ev.at
// and sets its timer; a start or stop meanwhile cancels it, and so does a
// config that no longer asks for it.
func (s *Supervisor) pendLocked(p *proc, ev evPending) {
	ph, ok := p.ph.(idle)
	if !ok {
		return
	}
	pd := &pendingStart{at: ev.at}
	p.ph = idle{status: ph.status, pending: pd}
	left := pendingNoteLocked(p, ev.now, ev.at)
	s.afterLocked(left, func() func() {
		effs := s.transitionLocked(p, evPendingDue{pd: pd})
		if len(effs) == 0 {
			return nil
		}
		return func() { _ = s.runEffects(effs) } // a launch, which reports its own failure
	})
}

// pendingDueLocked starts p for its pending restart pd, unless anything
// replaced it since: it goes on with its round and, as any start, launches
// once its prerequisites are ready, which it waits for without starting
// them (StartOptions.automatic).
func (s *Supervisor) pendingDueLocked(p *proc, ev evPendingDue) []effect {
	ph, ok := p.ph.(idle)
	if !ok || ph.pending != ev.pd || s.procs[p.cfg.Name] != p || p.removed || s.startsRefusedLocked() {
		return nil
	}
	token := p.startSeq
	// Clients and the port reservation see the start from now on, through
	// its preflight.
	defer s.changedLocked()
	p.ph = starting{req: startRequest{at: time.Now()}, token: token}
	var opt StartOptions
	return []effect{effLaunch{p: p, deps: s.depsLocked(p, opt), opt: opt, token: token}}
}
