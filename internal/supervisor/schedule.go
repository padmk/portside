package supervisor

import (
	"context"
	"fmt"
	"time"

	"github.com/padmk/portside/internal/supervisor/loop"
)

// ScheduleInterval is how often the wall clock is compared with the next
// scheduled runs. A short check instead of a timer per run, because timers
// follow the monotonic clock, which on macOS does not advance during sleep.
const ScheduleInterval = 15 * time.Second

// A server with a schedule starts at the times it matches, from now on
// only. Its next run is computed from when the schedule was first seen (or
// its expression changed), then from each firing. A firing missed by more
// than missedAfter (during sleep, or while the daemon was down) is skipped,
// not made up for. The latest scheduled run began at Last. The loop keeps
// both in its image, so a daemon restart keeps the next firing.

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

// scheduled reports whether r, whose view is v, starts from its
// schedule: a configured server with a schedule, not a temporary copy of
// one nor a dropped record.
func scheduled(r *rec, v loop.View) bool {
	return r.cfg.Schedule != nil && r.temp == nil && !v.Dropped
}

// syncSchedule is cur with its next run computed when the schedule is new
// or its expression changed, and cleared without a schedule (the latest
// run kept). It reports whether it changed.
func syncSchedule(r *rec, cur loop.ScheduleState, now time.Time) (loop.ScheduleState, bool) {
	if r.cfg.Schedule == nil || r.temp != nil {
		if cur.Expr == "" && cur.Next == 0 {
			return cur, false
		}
		return loop.ScheduleState{Last: cur.Last}, true
	}
	expr := r.cfg.Schedule.String()
	if cur.Expr == expr && cur.Next != 0 {
		return cur, false
	}
	return loop.ScheduleState{Expr: expr, Next: unixNano(r.cfg.Schedule.Next(now)), Last: cur.Last}, true
}

// setScheduleLocked syncs record r, whose view is v, from cur and queues
// the change for the loop. It returns the schedule as it now stands.
func (s *Supervisor) setScheduleLocked(r *rec, v loop.View, cur loop.ScheduleState, now time.Time) (loop.ScheduleState, bool) {
	next, changed := syncSchedule(r, cur, now)
	if changed {
		s.tellLocked(loop.SetSchedule{Record: v.ID, Expr: next.Expr, Next: next.Next})
	}
	return next, changed
}

// syncSchedulesLocked syncs every named server's schedule. The caller saves
// nothing: the loop saves what it queued.
func (s *Supervisor) syncSchedulesLocked() {
	if s.snap == nil {
		return
	}
	now := s.now()
	for _, v := range s.snap.Views {
		if r := s.recs[v.Name]; r != nil && !v.Dropped {
			s.setScheduleLocked(r, v, v.Schedule, now)
		}
	}
}

// checkSchedules asks for the start of every server whose scheduled run is
// due, with the schedule as its trigger; the loop skips one that is
// active. A disabled one skips it silently, and a firing found too late
// is skipped as missed. The latest run is set for a server that was not
// active before the request. Nothing starts once the shutdown began: a run
// due meanwhile happens in the next daemon.
func (s *Supervisor) checkSchedules() {
	s.mu.Lock()
	if s.ending || s.snap == nil {
		s.mu.Unlock()
		return
	}
	now := s.now()
	var due []loop.Start
	dirty := false
	for _, v := range s.snap.Views {
		r := s.recs[v.Name]
		if r == nil || !scheduled(r, v) {
			continue
		}
		cur, changed := s.setScheduleLocked(r, v, v.Schedule, now)
		dirty = dirty || changed
		if cur.Next == 0 || now.Before(clockOf(cur.Next)) {
			continue
		}
		dirty = true
		missed := now.Sub(clockOf(cur.Next)) > missedAfter
		nextRun := r.cfg.Schedule.Next(now)
		s.tellLocked(loop.SetSchedule{Record: v.ID, Expr: cur.Expr, Next: unixNano(nextRun)})
		switch {
		case !r.cfg.Enabled:
		case missed:
			logMissed(r, now, nextRun)
		default:
			due = append(due, loop.Start{Name: v.Name, Record: v.ID, Trigger: loop.TriggerSchedule})
			r.starts++
			if v.Status != loop.Starting && v.Status != loop.Running && v.Status != loop.Stopping && !v.Starting {
				s.tellLocked(loop.ScheduleRan{Record: v.ID, At: unixNano(now)})
			} else {
				logLine(r.logs, false, "scheduled run skipped: "+string(viewStatus(v, s.snap.Runs[v.Run], r.cfg.Oneshot)))
			}
		}
	}
	s.mu.Unlock()
	for _, start := range due {
		s.inform(start)
	}
	if dirty {
		s.changes.Notify()
	}
}

// logMissed notes in r's log that a scheduled run was skipped as missed,
// and when the next one, at next, is.
func logMissed(r *rec, now, next time.Time) {
	fmt.Fprintf(r.logs, "\r\n\x1b[2m── %s  scheduled run missed, next at %s ──\x1b[0m\r\n", now.Format("15:04:05"), next.Format("2006-01-02 15:04"))
}

// skipMissedLocked skips, as a daemon starts, every scheduled run whose
// time passed while no daemon ran, however recently.
func (s *Supervisor) skipMissedLocked() {
	if s.snap == nil {
		return
	}
	now := s.now()
	for _, v := range s.snap.Views {
		r := s.recs[v.Name]
		if r == nil || r.cfg.Schedule == nil || r.temp != nil || v.Schedule.Next == 0 || !now.After(clockOf(v.Schedule.Next)) {
			continue
		}
		nextRun := r.cfg.Schedule.Next(now)
		s.tellLocked(loop.SetSchedule{Record: v.ID, Expr: v.Schedule.Expr, Next: unixNano(nextRun)})
		logMissed(r, now, nextRun)
	}
}

// Recover brings the schedules up to date once the previous daemon's
// state is restored (New restores it): every scheduled run whose time
// passed while no daemon ran is skipped. Call once, before serving
// requests.
func (s *Supervisor) Recover() {
	s.mu.Lock()
	s.skipMissedLocked()
	s.mu.Unlock()
	s.waitOutbox()
}
