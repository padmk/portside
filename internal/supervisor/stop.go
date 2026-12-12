package supervisor

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"
)

// Stop ends a server gracefully: Ctrl-C to its process group, then SIGTERM,
// then SIGKILL. It returns when the process has exited, or with an error
// naming the process group when it is still present killWait after the
// SIGKILL; the server then shows Stopping with that note. During the daemon's
// shutdown it also waits for the final state write, so that nil means the
// server is not started again by the next daemon.
func (s *Supervisor) Stop(name string) error {
	return s.StopRun(name, 0)
}

// ErrRunChanged is StopRun's answer when the run it was given is no longer
// the server's: nothing was stopped.
var ErrRunChanged = errors.New("the server's process is no longer the one that was checked")

// StopRun is Stop for name's live run run (from ManagedRun), or for
// whatever name runs with run 0: once another run or none is the
// server's, it stops nothing and returns ErrRunChanged.
func (s *Supervisor) StopRun(name string, run int) error {
	_, sd, err := s.stop(name, false, run)
	if err != nil || sd == nil {
		return err
	}
	return sd.wait()
}

// stop ends name's run (only run, unless it is 0) and returns once it has
// ended, with the shutdown it was accepted during, if any. With restart it
// is a restart's stop: the server then waits in the starting phase for
// startRestart to launch the restart's start with the stop it returns.
func (s *Supervisor) stop(name string, restart bool, run int) (restartStop, *shutdown, error) {
	s.mu.Lock()
	p, ok := s.procs[name]
	if !ok {
		s.mu.Unlock()
		return restartStop{}, nil, fmt.Errorf("unknown server %q", name)
	}
	if run != 0 && (p.live() == nil || p.gen != run) {
		s.mu.Unlock()
		return restartStop{}, nil, ErrRunChanged
	}
	// The servers and the state are already handed to the new daemon,
	// which would not see this stop; like a start, it waits for the end.
	if s.closing && s.handoff {
		s.mu.Unlock()
		return restartStop{}, nil, errors.New("the daemon is upgrading in place; try again in a moment")
	}
	if restart && s.startsRefusedLocked() {
		// A restart would start nothing, and the server would be left
		// waiting for its start.
		s.mu.Unlock()
		return restartStop{}, nil, errShuttingDown
	}
	sd := s.shutdown
	if sd != nil {
		// A Stop after the final write would not reach the state.
		if sd.sealed {
			s.mu.Unlock()
			return restartStop{}, nil, errShuttingDown
		}
		sd.stopped[name] = true
	}
	p.retries = 0
	effs := s.transitionLocked(p, evStop{restart: restart})
	st := restartStop{p: p, seq: p.startSeq}
	// Without an end of its own to wait for, a stop waits for the one
	// under way: a second Ctrl-C would make tools such as docker compose
	// abort their own graceful shutdown. That is also one still ending the
	// group after its leader exited. A group still present after SIGKILL
	// fails the stop.
	ending := p.ending
	pgid := s.endings[ending].pgid
	s.mu.Unlock()
	if len(effs) > 0 {
		return st, sd, s.runEffects(effs)
	}
	if ending != nil {
		return st, sd, s.groupLeft(ending, pgid)
	}
	return st, sd, nil
}

// restartStop is a restart's stop, which startRestart follows with its
// start: the server, with the startSeq the stop left it, which is the
// token of the start it waits with and which a later Start or Stop
// changes.
type restartStop struct {
	p   *proc
	seq int
}

// stopRequest is the end of a server's live run under way: a Stop, a
// restart, the daemon's shutdown, or a usage sample over memory_limit,
// which is an ordinary stop whose note the stopped server keeps.
type stopRequest struct {
	note string // why memory_limit stopped it, "" for any other stop
	// restart marks a restart's stop: once the run has ended, the server
	// waits in the starting phase for the restart's start. A Stop
	// meanwhile clears it.
	restart bool
}

// ending is a termination of a server's process group under way: a stop
// of the run, or (orphans) the end of what its leader left in the group
// when it exited on its own, which signals the group once wait has reaped
// the leader (reaped). survived marks one that gave up on a group
// still present after SIGKILL: it stays recorded until watchSurvivor sees
// the group gone, so a Stop of the server's name ends the group again, no
// start of that name launches next to it and no upgrade hands over.
type ending struct {
	name     string
	pgid     int
	orphans  bool
	reaped   bool
	survived bool
}

// survivorPoll is how often watchSurvivor checks a group that outlived
// SIGKILL.
const survivorPoll = time.Second

// beginEndingLocked records that p's process group pgid is being ended and
// returns the channel endEnding closes once it is, or once the end gave up
// on a group still present after SIGKILL (groupLeft). One group has one
// end: this one replaces a group of p's name that outlived an earlier end,
// and the end of pgid's orphans under way (a Stop while a leader's
// leftovers are ended), which it ends again; the replaced end still closes
// its channel, but records nothing.
func (s *Supervisor) beginEndingLocked(p *proc, pgid int, orphans bool) chan struct{} {
	ch := make(chan struct{})
	p.ending = ch
	if s.endings == nil {
		s.endings = map[chan struct{}]ending{}
	}
	for old, e := range s.endings {
		if e.name == p.cfg.Name && (e.survived || (e.orphans && e.pgid == pgid)) {
			delete(s.endings, old)
		}
	}
	s.endings[ch] = ending{name: p.cfg.Name, pgid: pgid, orphans: orphans}
	return ch
}

// survivorLocked returns the end of a group of a server named name that
// is still present after SIGKILL, nil for none.
func (s *Supervisor) survivorLocked(name string) chan struct{} {
	for ch, e := range s.endings {
		if e.name == name && e.survived {
			return ch
		}
	}
	return nil
}

// groupLeft waits for the end ch of group pgid and returns a
// groupSurvivedError when the group is still present after it.
func (s *Supervisor) groupLeft(ch chan struct{}, pgid int) error {
	<-ch
	if pgid > 1 && s.sys.signalGroup(pgid, 0) == nil {
		return groupSurvivedError{pgid: pgid}
	}
	return nil
}

// groupStoppingLocked reports whether a stop is ending p's process group:
// the end of the orphans of a leader that exited on its own is not one,
// so a Stop then still ends the group its own way.
func (s *Supervisor) groupStoppingLocked(p *proc) bool {
	e, ok := s.endings[p.ending]
	return p.ending != nil && ok && !e.orphans && !e.survived
}

// endEnding closes ch once its end is over. A group still present then
// outlived SIGKILL: its end stays recorded as survived until
// watchSurvivor sees the group gone.
func (s *Supervisor) endEnding(ch chan struct{}) {
	s.mu.Lock()
	if e, ok := s.endings[ch]; ok && e.pgid > 1 && s.sys.signalGroup(e.pgid, 0) == nil {
		e.survived = true
		s.endings[ch] = e
		go s.watchSurvivor(ch, e.pgid)
	} else {
		delete(s.endings, ch)
	}
	s.changedLocked()
	s.mu.Unlock()
	close(ch)
}

// watchSurvivor forgets the end ch of group pgid, which outlived SIGKILL,
// once the group is gone, or once a later end replaced it.
func (s *Supervisor) watchSurvivor(ch chan struct{}, pgid int) {
	for {
		time.Sleep(survivorPoll)
		s.mu.Lock()
		e, ok := s.endings[ch]
		gone := ok && s.sys.signalGroup(pgid, 0) != nil
		if gone {
			delete(s.endings, ch)
			if p := s.procs[e.name]; p != nil && p.live() == nil && p.note == (groupSurvivedError{pgid: pgid}).Error() {
				p.note = ""
				s.saveLocked()
			}
			s.changedLocked()
		}
		s.mu.Unlock()
		if !ok || gone {
			return
		}
	}
}

// endingLocked returns a termination under way for a server named name.
func (s *Supervisor) endingLocked(name string) chan struct{} {
	for ch, e := range s.endings {
		if e.name == name {
			return ch
		}
	}
	return nil
}

var errShuttingDown = errors.New("the daemon is shutting down")

// shutdown is the daemon's shutdown under way. From its start no server
// starts; Stops are still accepted while the process groups drain, and
// each one leaves its server out of the final state. Once the groups have
// drained, Stop is sealed and the final state is written once.
type shutdown struct {
	stopped map[string]bool // the servers a Stop was accepted for
	sealed  bool            // Stop is refused: the final state is being written
	saved   chan struct{}   // closed once the final state is written
	err     error           // the final write's result, set before saved closes
	// deadline is how long a Stop waits for saved after its own end.
	deadline time.Duration
}

// finalSaveWait bounds how long a Stop accepted during the shutdown waits
// for the final state write beyond the longest stop of the drain.
const finalSaveWait = 10 * time.Second

// wait returns the result of the final state write, or an error when it
// has not come before the drain could have ended.
func (sd *shutdown) wait() error {
	select {
	case <-sd.saved:
		if sd.err != nil {
			return fmt.Errorf("stopped, but the daemon could not save that it should stay stopped: %w", sd.err)
		}
		return nil
	case <-time.After(sd.deadline):
		return errors.New("stopped, but the daemon has not yet saved that it should stay stopped")
	}
}

// Shutdown stops every server and records which the next daemon start
// restores: the servers the user wanted running when it began, less those
// a Stop was accepted for while the process groups drained. Once they
// have, it seals Stop, calls drained (the daemon refuses API commands
// there), and writes the state once, without the process groups that
// have ended, whose ids an unrelated program may get before the next
// start.
func (s *Supervisor) Shutdown(drained func()) {
	s.mu.Lock()
	st := s.stateLocked()
	sd := &shutdown{stopped: map[string]bool{}, saved: make(chan struct{})}
	for name, p := range s.procs {
		// No automatic restart follows a shutdown, also not one waiting for
		// its prerequisites; the server stays among those to restore.
		if p.pending() != nil {
			s.transitionLocked(p, evCancelPending{})
		}
		if e, ok := st.Servers[name]; ok && !e.RestartAt.IsZero() {
			e.RestartAt, e.Retries = time.Time{}, 0
			e.Note = p.note
			st.Servers[name] = e
		}
		sd.deadline = max(sd.deadline, p.running.Stop, p.cfg.Stop)
	}
	// terminate's grace defaults to 10 s, then SIGTERM for 3 s and SIGKILL
	// for killWait.
	sd.deadline = max(sd.deadline, 10*time.Second) + 3*time.Second + killWait + finalSaveWait
	s.shutdown = sd
	s.closing = true
	s.handoff = false
	s.handoffEnd.Broadcast()
	var wg sync.WaitGroup
	// Stops still ending a group, also after its leader exited or its
	// server was removed: a second Ctrl-C would make tools such as docker
	// compose abort their own graceful shutdown.
	for ending := range s.endings {
		wg.Go(func() { <-ending })
	}
	for _, p := range s.procs {
		switch {
		case p.request() != nil:
			s.transitionLocked(p, evStop{}) // a start under way goes no further
		case p.live() == nil || s.groupStoppingLocked(p):
		default:
			effs := s.transitionLocked(p, evStop{})
			wg.Go(func() { _ = s.runEffects(effs) }) // a group left after SIGKILL is in the note
		}
	}
	s.changedLocked()
	// Runs adopted after an upgrade during which a stop came: closing
	// keeps their exits from starting anything.
	observe := s.observeAdoptedLocked()
	s.mu.Unlock()
	observe()
	wg.Wait()
	s.mu.Lock()
	sd.sealed = true
	s.mu.Unlock()
	if drained != nil {
		drained()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.stateLocked()
	st.Running = slices.DeleteFunc(st.Running, func(name string) bool { return sd.stopped[name] })
	for name := range sd.stopped {
		if e, ok := now.Servers[name]; ok {
			st.Servers[name] = e
		}
	}
	for name, g := range st.Groups {
		if p := s.procs[name]; (p == nil || p.live() == nil) && s.sys.signalGroup(g.PID, 0) != nil {
			delete(st.Groups, name)
		}
	}
	st.Saved = time.Now()
	sd.err = writeState(s.state, st)
	s.savedLocked(sd.err)
	close(sd.saved)
	for _, p := range s.procs {
		p.logs.Close()
	}
}
