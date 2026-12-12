package supervisor

import (
	"context"
	"fmt"
	"log"
	"time"
)

// ScheduleInterval is how often the wall clock is compared with the next
// scheduled runs. A short check instead of a timer per run, because timers
// follow the monotonic clock, which on macOS does not advance during sleep.
const ScheduleInterval = 15 * time.Second

// A server with a schedule starts at the times it matches, from now on
// only. nextRun is the next of those, computed from when the schedule was
// first seen (or its expression changed), then from each firing. A firing
// missed by more than missedAfter (during sleep, or while the daemon was
// down) is skipped, not made up for. lastRun is when the latest scheduled
// run began. Both are kept in the state file, so an upgrade in place
// keeps the next firing.

// missedAfter is how late a check may find a firing and still run it: a
// check every ScheduleInterval finds every firing within it while the
// computer is awake.
const missedAfter = 4 * ScheduleInterval

// runSchedules checks the schedules every ScheduleInterval until ctx ends.
func (s *Supervisor) runSchedules(ctx context.Context) {
	tick := time.NewTicker(ScheduleInterval)
	defer tick.Stop()
	for {
		s.checkSchedules()
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// scheduledLocked reports whether p starts from its schedule: a configured
// server with a schedule, not a temporary copy of one.
func scheduledLocked(p *proc) bool {
	return p.cfg.Schedule != nil && p.temp == nil && !p.removed
}

// syncScheduleLocked computes p's next run when its schedule is new or its
// expression changed, and forgets it without a schedule. It reports whether
// anything changed.
func syncScheduleLocked(p *proc, now time.Time) bool {
	if !scheduledLocked(p) {
		if p.scheduleExpr == "" && p.nextRun.IsZero() {
			return false
		}
		p.scheduleExpr, p.nextRun = "", time.Time{}
		return true
	}
	expr := p.cfg.Schedule.String()
	if p.scheduleExpr == expr && !p.nextRun.IsZero() {
		return false
	}
	p.scheduleExpr, p.nextRun = expr, p.cfg.Schedule.Next(now)
	return true
}

// syncSchedulesLocked runs syncScheduleLocked for every server and saves
// the state when a next run changed, so a run due before the next save is
// not lost to a daemon restart.
func (s *Supervisor) syncSchedulesLocked() {
	now := s.now()
	changed := false
	for _, p := range s.procs {
		if syncScheduleLocked(p, now) {
			changed = true
		}
	}
	if changed {
		s.saveLocked()
	}
}

// checkSchedules starts the servers whose scheduled run is due, through
// Start with the schedule as its trigger. A server that is starting,
// running or stopping skips the run, noted in its log; a disabled one
// skips it silently, and a firing found too late is skipped as missed.
// Nothing starts while the daemon shuts down or upgrades in place; a run
// due meanwhile happens at the first check after a failed upgrade, or in
// the daemon that took over, unless it is missed by then.
func (s *Supervisor) checkSchedules() {
	s.mu.Lock()
	if s.startsRefusedLocked() {
		s.mu.Unlock()
		return
	}
	now := s.now()
	var due []string
	changed := false
	for _, name := range s.order {
		p := s.procs[name]
		if p == nil {
			continue
		}
		if syncScheduleLocked(p, now) {
			changed = true
		}
		if p.nextRun.IsZero() || now.Before(p.nextRun) {
			continue
		}
		changed = true
		missed := now.Sub(p.nextRun) > missedAfter
		p.nextRun = p.cfg.Schedule.Next(now)
		switch {
		case !p.cfg.Enabled:
		case missed:
			logMissed(p, now)
		case p.alive():
			fmt.Fprintf(p.logs, "\r\n\x1b[2m── %s  scheduled run skipped: %s ──\x1b[0m\r\n", now.Format("15:04:05"), p.status())
		default:
			p.lastRun = now
			due = append(due, name)
		}
	}
	if changed {
		s.saveLocked()
		s.changedLocked()
	}
	s.mu.Unlock()
	for _, name := range due {
		if err := s.Start(name, StartOptions{trigger: triggerSchedule}); err != nil {
			log.Printf("schedule: %s: %v", name, err)
		}
	}
}

// logMissed notes in p's log that a scheduled run was skipped as missed,
// and when the next one is; nextRun is already the next one.
func logMissed(p *proc, now time.Time) {
	fmt.Fprintf(p.logs, "\r\n\x1b[2m── %s  scheduled run missed, next at %s ──\x1b[0m\r\n", now.Format("15:04:05"), p.nextRun.Format("2006-01-02 15:04"))
}

// skipMissedLocked skips, on a cold start, every scheduled run whose time
// passed while no daemon ran, however recently: only a daemon that took
// over in place goes on with a run due during the upgrade, within
// missedAfter.
func (s *Supervisor) skipMissedLocked() {
	now := s.now()
	for _, p := range s.procs {
		if scheduledLocked(p) && !p.nextRun.IsZero() && now.After(p.nextRun) {
			p.nextRun = p.cfg.Schedule.Next(now)
			logMissed(p, now)
		}
	}
}
