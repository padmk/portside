package supervisor

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/paths"
)

// persisted survives daemon restarts: which servers the user wants running
// and which process groups the previous daemon left behind.
type persisted struct {
	Running []string             `json:"running"`
	Groups  map[string]pidStamp  `json:"groups,omitempty"`
	Servers map[string]exitState `json:"servers,omitempty"`
	// Temporary lists the temporary servers that run in other checkouts.
	Temporary []temporary `json:"temporary,omitempty"`
	// Saved is when the file was written; every group in Groups had its
	// leader alive then (see orphanedGroup).
	Saved time.Time `json:"saved,omitzero"`
}

type exitState struct {
	Status  Status    `json:"status"`
	Note    string    `json:"note,omitempty"`
	Code    int       `json:"exitCode"`
	HasExit bool      `json:"hasExit"`
	At      time.Time `json:"exitedAt"`
	// What hooks have reported, so a restart or an upgrade neither repeats
	// nor forgets it.
	Trigger       string    `json:"trigger,omitempty"`
	Streak        int       `json:"streak,omitempty"`
	Incident      string    `json:"incident,omitempty"`
	IncidentSince time.Time `json:"incidentSince,omitzero"`
	// RestartAt is when a pending automatic restart after a crash starts
	// the server (for one already waiting for its prerequisites, at once),
	// and Retries the restarts of its round so far.
	RestartAt time.Time `json:"restartAt,omitzero"`
	Retries   int       `json:"retries,omitempty"`
	// RetryAt is when a v0.12.2 daemon's retry after the removed
	// retry_after was due; only legacyRetries reads it.
	RetryAt time.Time `json:"retryAt,omitzero"`
	// The schedule's next run, the expression it was computed for, and
	// the latest scheduled run.
	Schedule string    `json:"schedule,omitempty"`
	NextRun  time.Time `json:"nextRun,omitzero"`
	LastRun  time.Time `json:"lastRun,omitzero"`
	// When a task's latest run or start attempt ended and its last run
	// that succeeded did (settledAt and doneAt), and when the start of a
	// server still waiting for its dependencies was asked for: an upgrade
	// in place goes on with that request, which runs it served count for.
	SettledAt   time.Time `json:"settledAt,omitzero"`
	DoneAt      time.Time `json:"doneAt,omitzero"`
	RequestedAt time.Time `json:"requestedAt,omitzero"`
}

type pidStamp struct {
	PID   int    `json:"pid"`
	Start string `json:"start"`
}

func statePath(stateDir string) string { return filepath.Join(stateDir, "state.json") }

func (s *Supervisor) saveLocked() {
	if s.closing {
		return // a shutdown writes its final state once; a handoff saved before it began
	}
	s.savedLocked(writeState(s.state, s.stateLocked()))
}

// savedLocked records whether a state write worked, logging when that
// changes: without the file, a server the user stopped starts again after
// a daemon crash.
func (s *Supervisor) savedLocked(err error) {
	msg := ""
	if err != nil {
		// The temporary file's name changes with every write.
		if pe, ok := errors.AsType[*fs.PathError](err); ok {
			err = pe.Err
		}
		msg = fmt.Sprintf("%s: %v", paths.ShortenHome(filepath.Dir(s.state)), err)
	}
	if msg == s.saveErr {
		return
	}
	switch {
	case msg != "" && s.saveErr == "":
		log.Printf("state: cannot save to %s; servers stopped since may start again after a crash", msg)
	case msg == "":
		log.Print("state: saved again")
	}
	s.saveErr = msg
	s.changedLocked()
}

// SaveError reports why the server state could not be saved, or "" when the
// last write worked.
func (s *Supervisor) SaveError() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveErr
}

func (s *Supervisor) stateLocked() persisted {
	st := persisted{Groups: map[string]pidStamp{}, Servers: map[string]exitState{}, Saved: time.Now()}
	for _, name := range s.order {
		p := s.procs[name]
		if p == nil {
			continue
		}
		st.Servers[name] = exitState{
			Status: p.status(), Note: p.note, Code: p.exitCode, HasExit: p.hasExit, At: p.exitedAt,
			Trigger: p.trigger, Streak: p.streak, Incident: p.incident, IncidentSince: p.incidentSince,
			Schedule: p.scheduleExpr, NextRun: p.nextRun, LastRun: p.lastRun,
			SettledAt: p.settledAt, DoneAt: p.doneAt,
		}
		if req := p.request(); req != nil {
			e := st.Servers[name]
			if req.trigger == "" {
				// An automatic restart waiting for its prerequisites is
				// saved as a pending one due at once: the next daemon goes
				// on with it, with its round's budget, and starts no
				// prerequisite for it.
				e.RestartAt, e.Retries = s.now(), p.retries
			} else {
				e.RequestedAt = req.at
			}
			st.Servers[name] = e
		}
		if pd := p.pending(); pd != nil {
			e := st.Servers[name]
			e.RestartAt, e.Retries = pd.at, p.retries
			st.Servers[name] = e
		}
		if p.wanted() {
			st.Running = append(st.Running, name)
		}
		if p.live() != nil {
			st.Groups[name] = pidStamp{PID: p.live().pid, Start: p.live().pidStart}
		}
		if p.temp != nil && !p.removed {
			st.Temporary = append(st.Temporary, *p.temp)
		}
	}
	return st
}

func writeState(path string, st persisted) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), paths.DirMode); err != nil {
		return err
	}
	return paths.WriteFile(path, data)
}

func (s *Supervisor) load() persisted {
	var st persisted
	data, err := os.ReadFile(s.state)
	if err == nil {
		_ = json.Unmarshal(data, &st)
	}
	legacyRetries(&st)
	return st
}

// legacyRetries reads what a v0.12.2 daemon saved for a server whose
// restarts had given up and that waited for its retry after retry_after
// (RetryAt), a setting this daemon no longer has: the server stays down
// as its restarts left it, so it is not among those to start, and its note
// loses the announced retry.
func legacyRetries(st *persisted) {
	for name, e := range st.Servers {
		if e.RetryAt.IsZero() {
			continue
		}
		st.Running = slices.DeleteFunc(st.Running, func(n string) bool { return n == name })
		e.RetryAt = time.Time{}
		e.Note, _, _ = strings.Cut(e.Note, restartingNote)
		st.Servers[name] = e
	}
}

// Recover ends process groups orphaned by a daemon that died without
// cleaning up, then starts the servers that were running before (if the
// config asks for it and restore is set). Servers taken over by Adopt are
// left running, and observed from its end when restore is set, which also
// stops those no longer configured; without it (a stop came during the
// upgrade) the caller shuts down next, which observes and stops them.
// Call once, before serving requests.
func (s *Supervisor) Recover(restore bool) {
	// Without restore (a stop came during the upgrade), Shutdown observes
	// the adopted runs, once nothing starts.
	observeAdopted := restore
	s.mu.Lock()
	if !s.upgraded {
		s.skipMissedLocked()
	}
	st := s.previous
	s.previous = persisted{}
	removed := s.adoptedRemoved
	s.adoptedRemoved = nil
	exited := s.handoffRestarts
	s.handoffRestarts = nil
	gone := s.handoffExited
	s.handoffExited = nil
	// Servers adopted from the daemon this process replaced keep running.
	adopted := map[int]bool{}
	for _, p := range s.procs {
		if p.live() != nil {
			adopted[p.live().pid] = true
		}
	}
	// A group's leader was alive when the state was saved and, unless it
	// exited during an upgrade, when the previous daemon last wrote the
	// server's log: a crashed daemon's servers outlive it.
	alive := map[string]time.Time{}
	for name := range st.Groups {
		alive[name] = st.Saved
		if p := s.procs[name]; p != nil && !gone[name] && p.logs.previousWrite.After(st.Saved) {
			alive[name] = p.logs.previousWrite
		}
	}
	for name, last := range st.Servers {
		// An adopted server that exited since keeps what its exit recorded.
		if p := s.procs[name]; p != nil && p.live() == nil && !gone[name] && !s.handedOver[name] {
			p.exitCode, p.hasExit, p.exitedAt = last.Code, last.HasExit, last.At
			if last.Status == Crashed || last.Status == Exited || last.Status == Blocked {
				// A restart it announced is scheduled again below, or not at all.
				s.transitionLocked(p, evSettle{status: last.Status})
				p.note, _, _ = strings.Cut(last.Note, restartingNote)
			}
		}
	}
	s.mu.Unlock()
	for name, g := range st.Groups {
		if g.PID <= 1 || g.Start == "" || adopted[g.PID] {
			continue
		}
		if !s.orphanedGroup(g, alive[name]) {
			if s.sys.signalGroup(g.PID, 0) == nil {
				log.Printf("recover: left process group %d (%s) alone: its processes cannot be tied to the server", g.PID, name)
			}
			continue
		}
		_ = s.sys.signalGroup(g.PID, syscall.SIGTERM)
		for i := 0; i < 30 && s.sys.signalGroup(g.PID, 0) == nil; i++ {
			time.Sleep(100 * time.Millisecond)
		}
		// Checked again: a group that emptied meanwhile may have given its
		// id to an unrelated program.
		if s.sys.signalGroup(g.PID, 0) == nil && s.orphanedGroup(g, alive[name]) {
			_ = s.sys.signalGroup(g.PID, syscall.SIGKILL)
		}
	}
	// Servers that exited during the upgrade restart as after a crash, and
	// those started again after they exited before it run, whatever
	// restore says; a stop requested meanwhile (restore false) wins.
	started := map[string]bool{}
	if restore {
		for _, r := range exited {
			started[r.name] = true
			if r.req == nil {
				_ = s.start(r.name, StartOptions{}) // the round its restarts belong to goes on
				continue
			}
			s.startAfterHandoff(r.name, *r.req)
		}
	}
	s.mu.Lock()
	// A pending automatic restart goes on with the time it had
	// left and the restarts its round used, after an upgrade in place, or
	// after a crash when restore brings servers back.
	if restore && (s.upgraded || s.cfg.Restore) {
		for name, last := range st.Servers {
			p := s.procs[name]
			if p == nil || p.live() != nil || gone[name] || started[name] || !p.cfg.Enabled || p.removed {
				continue
			}
			switch {
			case !last.RestartAt.IsZero() && p.cfg.Restart != config.RestartNo:
				p.retries = last.Retries
				s.scheduleRestartLocked(p, s.now(), last.RestartAt)
			case !last.RestartAt.IsZero():
				// The config no longer restarts it: it stays down.
				started[name] = true
				continue
			default:
				continue
			}
			started[name] = true
			s.changedLocked()
		}
	}
	// An upgrade in place keeps every wanted server, such as one that was
	// still starting, whatever restore says; it is not a restore, so the
	// server keeps the trigger of its round.
	upgrade := restore && s.upgraded
	restore = restore && s.cfg.Restore
	s.mu.Unlock()
	// After an upgrade the start goes on with the request the previous
	// daemon was serving, so a task that ended during it (with an unknown
	// result) fails the server waiting for it instead of running again.
	var since time.Time
	if upgrade {
		since = st.Saved
	}
	if restore || upgrade {
		for _, name := range st.Running {
			// A server that exited during the upgrade was handled above, by
			// its restart policy, and an adopted one follows its own state
			// (a task that finished since is done).
			if started[name] || gone[name] || s.handedOver[name] {
				continue
			}
			s.mu.Lock()
			p, ok := s.procs[name]
			// A restart already pending keeps its time, and an
			// adopted server runs.
			enabled := ok && p.cfg.Enabled && !p.removed && p.pending() == nil && p.live() == nil
			trigger := triggerRestore
			if ok && upgrade && p.trigger != "" {
				trigger = p.trigger
			}
			// The request the previous daemon was serving, when the server
			// waited for its dependencies: a task's run that served it
			// serves it still.
			requested := since
			if last := st.Servers[name]; ok && upgrade && !last.RequestedAt.IsZero() {
				requested = last.RequestedAt
			}
			s.mu.Unlock()
			if enabled {
				_ = s.Start(name, StartOptions{trigger: trigger, Since: requested})
			}
		}
	}
	s.mu.Lock()
	s.saveLocked()
	// The adopted runs are observed from now on, so a start asked for after
	// one that has ended runs only now.
	observe := func() {}
	if observeAdopted {
		observe = s.observeAdoptedLocked()
	}
	s.mu.Unlock()
	observe()
	if !observeAdopted {
		// Shutdown stops them once it has started the observers that see
		// their exits.
		return
	}
	for _, name := range removed {
		go func() { _ = s.Stop(name) }()
	}
}

// startAfterHandoff runs the start req asked for after name's run, which
// ended during the upgrade, as wait would have: with the request's own
// time, so a task it waits for that ran since serves it, and without the
// check of a task's own run, which ended before the request.
func (s *Supervisor) startAfterHandoff(name string, req startRequest) {
	s.mu.Lock()
	p := s.procs[name]
	if p == nil || p.live() != nil || p.request() != nil || s.startsRefusedLocked() {
		s.mu.Unlock()
		return
	}
	if req.at.IsZero() {
		req.at = time.Now() // a daemon before Next did not say when
	}
	req.trigger = cmp.Or(req.trigger, triggerStart)
	p.retries = 0
	s.transitionLocked(p, evRequest{req: req})
	deps, token := s.depsLocked(p, StartOptions{trigger: req.trigger}), p.startSeq
	s.mu.Unlock()
	_ = s.launch(p, deps, StartOptions{trigger: req.trigger, Since: req.at}, token)
}

// restoreHistoryLocked brings back what the hooks knew about each server
// before this daemon started: the trigger of its round of runs, its crash
// streak and the problem a hook reported, so reports from an upgrade or a
// restart on continue them, each schedule's next and latest run, so a run
// is neither repeated nor lost, and when a task's runs ended, so a request
// is not served twice. Recover reads when a waiting server's start was
// asked for from the saved state itself.
func (s *Supervisor) restoreHistoryLocked(saved map[string]exitState) {
	for name, last := range saved {
		if p := s.procs[name]; p != nil {
			p.trigger, p.streak, p.incident, p.incidentSince = last.Trigger, last.Streak, last.Incident, last.IncidentSince
			p.scheduleExpr, p.nextRun, p.lastRun = last.Schedule, last.NextRun, last.LastRun
			p.settledAt, p.doneAt = last.SettledAt, last.DoneAt
		}
	}
}

// orphanedGroup reports whether the process group g still holds only
// processes a server started, so ending it cannot hit an unrelated program
// that got the recycled id. A live leader must have the saved start time.
// Without the leader, every member must have started between the leader's
// start and alive, a time the leader was known to live: it held the id
// until then, so a group with that id that an unrelated program creates
// later has only members started after it.
func (s *Supervisor) orphanedGroup(g pidStamp, alive time.Time) bool {
	if s.sys.processStart(g.PID) != "" {
		return s.sys.sameStart(g.PID, g.Start)
	}
	from, err := time.ParseInLocation(startLayout, g.Start, time.Local)
	if err != nil || alive.IsZero() {
		return false // saved by a daemon that did not record enough
	}
	// ps shows whole seconds, so a member started in the second of alive
	// cannot be placed on either side of it.
	until := alive.Truncate(time.Second)
	members := s.sys.groupMembers(g.PID)
	if len(members) == 0 {
		return false
	}
	for _, started := range members {
		if started.Before(from) || !started.Before(until) {
			return false
		}
	}
	return true
}

// groupMembers returns the start times of the processes in group pgid.
// A process whose start time cannot be read gets the zero time, which no
// group verifies with.
func groupMembers(pgid int) []time.Time {
	cmd := exec.Command("ps", "-A", "-o", "pgid=,lstart=")
	cmd.Env = cLocaleEnv()
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	var members []time.Time
	for line := range strings.Lines(string(out)) {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		if id, err := strconv.Atoi(f[0]); err != nil || id != pgid {
			continue
		}
		started, _ := time.ParseInLocation(startLayout, strings.Join(f[1:], " "), time.Local)
		members = append(members, started)
	}
	return members
}
