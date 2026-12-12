package supervisor

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/creack/pty"
	"github.com/padmk/portside/internal/paths"
	"github.com/padmk/portside/internal/ports"
)

// StartOptions tune Start.
type StartOptions struct {
	// Since is when the start was asked for, now when zero. A task that a
	// server depends on counts as done after a successful run that ended at
	// or after it, so starts asked for together (a bulk start) share one run.
	Since time.Time
	// trigger is what asks for the start; "" (an automatic restart) keeps
	// the one that began the round.
	trigger string
}

// automatic reports whether the start is an automatic restart, which goes
// on with its round: it waits for the server's direct prerequisites to be
// ready and starts none of them (see launch).
func (o StartOptions) automatic() bool { return o.trigger == "" }

// dependencyWait is how long a start waits for each prerequisite to be
// ready.
const dependencyWait = 3 * time.Minute

// Start launches a server and, first, every server it depends on. It returns
// once the launch has been initiated; readiness is reported through status.
func (s *Supervisor) Start(name string, opt StartOptions) error {
	if opt.trigger == "" {
		opt.trigger = triggerStart
	}
	return s.start(name, opt)
}

// start is Start with opt.trigger as given.
func (s *Supervisor) start(name string, opt StartOptions) error {
	s.mu.Lock()
	p, ok := s.procs[name]
	if !ok {
		s.mu.Unlock()
		return fmt.Errorf("unknown server %q", name)
	}
	if s.startsRefusedLocked() {
		s.mu.Unlock()
		return errShuttingDown
	}
	if old := s.survivorLocked(name); old != nil {
		// Never next to a group of the server that outlived SIGKILL; a Stop
		// ends it again.
		err := groupSurvivedError{pgid: s.endings[old].pgid}
		s.mu.Unlock()
		return err
	}
	// An explicit start gets a fresh automatic-restart budget; an automatic
	// restart (no trigger) goes on with its round's.
	if opt.trigger != "" {
		p.retries = 0
	}
	if p.live() != nil {
		// A server that is stopping, or whose process has ended and whose
		// last output is still draining, starts again once wait has
		// recorded the exit, unless a later Stop withdraws the request.
		// The request is recorded under the same lock as the check, so an
		// exit in between cannot miss it. A task's run in progress
		// satisfies a start asked for together with others (Since), as it
		// does a dependency.
		s.transitionLocked(p, evRequest{req: startRequest{trigger: opt.trigger, at: opt.Since}, after: s.startAfterRunLocked(p, opt.Since)})
		s.mu.Unlock()
		return nil
	}
	// A start under way serves this one too, except an automatic restart's
	// for an explicit start, which replaces it: the explicit one starts the
	// prerequisites the automatic one only waits for.
	req := p.request()
	pending := req != nil && (req.trigger != "" || opt.automatic())
	// A task whose run since this request ended (one a dependent of it in
	// the same bulk start ran) is not run again for it, done or failed.
	done := false
	if p.cfg.Oneshot && !opt.Since.IsZero() && !p.settledAt.Before(opt.Since) {
		state := taskStateLocked(p, opt.Since)
		done = state == taskDone || state == taskFailed
	}
	if pending || done {
		s.mu.Unlock()
		return nil
	}
	// Dependencies come from the definition, so a temporary server shares
	// its origin's dependencies. They are read under the lock that reserves
	// the start, so a config reload cannot mix two versions.
	deps := s.depsLocked(p, opt)
	if opt.Since.IsZero() {
		opt.Since = time.Now()
	}
	s.transitionLocked(p, evRequest{req: startRequest{trigger: opt.trigger, at: opt.Since}})
	token := p.startSeq
	s.mu.Unlock()
	return s.launch(p, deps, opt, token)
}

// launch starts deps in order and then p, while token is p's start under
// way. It is the one way to a server's process: every start, whichever
// route asked for it, launches through startWhenReady, which waits until
// each of the server's direct prerequisites is ready, and a prerequisite
// that launch starts has its own prerequisites before it in deps. An
// automatic restart (opt.automatic) starts none of them: it waits for its
// direct prerequisites, also through a stop or a crash of one, until they
// are ready or the wait gives up, which leaves the server crashed with a
// note naming the prerequisite. The start holds p itself, so a rename
// meanwhile does not end it; a Stop or a newer start ends the wait.
func (s *Supervisor) launch(p *proc, deps []*proc, opt StartOptions, token int) error {
	s.mu.Lock()
	if opt.Since.IsZero() {
		// The request's own time, which a task it waits for is measured by.
		opt.Since = time.Now()
		if req := p.request(); req != nil && p.startingWith(token) {
			opt.Since = req.at
		}
	}
	if len(deps) == 0 {
		s.mu.Unlock()
		err := s.startOne(p, opt, token)
		if errors.Is(err, errPrerequisiteUnready) {
			// A config reload added a prerequisite since the request.
			go func() { _ = s.startWhenReady(p, opt, token, map[*proc]time.Time{}) }()
			return nil
		}
		return err
	}
	names := make([]string, len(deps))
	for i, d := range deps {
		names[i] = d.cfg.Name
	}
	if p.startingWith(token) {
		p.note = "waiting for " + strings.Join(names, ", ")
		if opt.trigger != "" {
			p.trigger = opt.trigger
		}
		s.changedLocked()
	}
	s.mu.Unlock()
	still := func() bool { return p.startingWith(token) }
	// Dependencies start in order; each must be ready before the next starts.
	// A Stop of the target (or shutdown) cancels the rest of the chain. The
	// chain holds the dependencies themselves, so one renamed meanwhile is
	// still started and waited for.
	go func() {
		// When each prerequisite's wait gives up: the first wait for it
		// begins dependencyWait, which a later wait for it goes on with.
		waits := map[*proc]time.Time{}
		for _, d := range deps {
			if opt.automatic() {
				break // it waits for its direct prerequisites below
			}
			dep := s.reserveDependency(p, token, d, opt.Since)
			name := dep.name
			switch {
			case dep.withdrawn:
				return
			case dep.p == nil || dep.done:
				continue // a run since the request satisfies it
			case dep.failed != "":
				// A run since the request failed: the same request does not
				// run it again.
				s.failStart(p, token, fmt.Sprintf("dependency %s failed: %s", name, dep.failed))
				return
			}
			if err := s.startWhenReady(dep.p, StartOptions{trigger: triggerStart, Since: opt.Since}, dep.token, waits); err != nil {
				s.failStart(p, token, fmt.Sprintf("dependency %s failed: %v", name, err))
				return
			}
			if s.awaitPrerequisite(p, token, opt, dep.p, name, waits, still) != nil {
				return
			}
		}
		_ = s.startWhenReady(p, opt, token, waits) // which reports its own failure
	}()
	return nil
}

// errPrerequisiteUnready is startOne's answer when a direct prerequisite of
// the server is no longer ready at the launch: startWhenReady waits for it
// again.
var errPrerequisiteUnready = errors.New("a prerequisite is not ready")

// startWhenReady launches p, while token is its start under way with opt,
// once every one of its direct prerequisites is ready at the same time:
// it checks each again, live, and waits for one that is not (within the
// deadline of waits for it), before startOne, which checks them once more
// under the lock it launches the process under and sends the start back
// here when one is no longer ready. A failed wait fails the start, as a
// missing prerequisite does, and is returned; nil once p was launched, or
// its start withdrawn.
func (s *Supervisor) startWhenReady(p *proc, opt StartOptions, token int, waits map[*proc]time.Time) error {
	still := func() bool { return p.startingWith(token) }
	for {
		d, name := s.unreadyPrerequisite(p, token, opt)
		if d == nil {
			err := s.startOne(p, opt, token)
			if errors.Is(err, errPrerequisiteUnready) {
				continue
			}
			if err != nil {
				s.failStart(p, token, err.Error())
			}
			return err
		}
		if err := s.awaitPrerequisite(p, token, opt, d, name, waits, still); err != nil {
			if errors.Is(err, errStartWithdrawn) {
				return nil
			}
			return err
		}
	}
}

// unreadyPrerequisite returns, for p's start with token and opt, the first
// of p's direct prerequisites that is not ready now, checked as a wait for
// it does (a server's port probed live), and its name; nil when every one
// is, when p already runs or when the start is no longer under way, for
// startOne to settle.
func (s *Supervisor) unreadyPrerequisite(p *proc, token int, opt StartOptions) (*proc, string) {
	s.mu.Lock()
	var ds []*proc
	var names []string // read under the lock, which a config reload changes them under
	if p.live() == nil && p.startingWith(token) {
		for _, name := range p.cfg.DependsOn {
			if d := s.procs[name]; d != nil && !d.removed {
				ds, names = append(ds, d), append(names, name)
			}
		}
	}
	s.mu.Unlock()
	for i, d := range ds {
		if s.waitReady(context.Background(), s.configuredAs(d), names[i], prerequisiteSince(opt), 0, readyWait{once: true}) != nil {
			return d, names[i]
		}
	}
	return nil, ""
}

// prerequisiteSince is the time a task p's start with opt waits for must
// have succeeded at or after: the request's, or for an automatic restart,
// which asks for no run of its own, any time (its last run).
func prerequisiteSince(opt StartOptions) time.Time {
	if opt.automatic() {
		return time.Time{}
	}
	return opt.Since
}

// unreadyPrerequisiteLocked returns the first of p's direct prerequisites
// in the config that is not ready (readyLastSeenLocked) for its start with
// opt; nil when every one is. It is the admission rule startOne checks
// under the lock that launches the process.
func (s *Supervisor) unreadyPrerequisiteLocked(p *proc, opt StartOptions) *proc {
	since := prerequisiteSince(opt)
	for _, name := range p.cfg.DependsOn {
		if d := s.procs[name]; d != nil && !d.removed && !readyLastSeenLocked(d, since) {
			return d
		}
	}
	return nil
}

// awaitPrerequisite waits, for p's start with token and opt, until its
// prerequisite d, known as name, is ready, within what is left of the
// deadline waits holds for d (dependencyWait from the first wait), and
// reports whether the start goes on. An automatic restart waits through
// any state for a task's last run; an explicit start for a task's run
// since its request, failing at once when d stopped or failed. A wait
// that gives up fails the start, and its error says why; one that still
// withdrew returns errStartWithdrawn.
func (s *Supervisor) awaitPrerequisite(p *proc, token int, opt StartOptions, d *proc, name string, waits map[*proc]time.Time, still func() bool) error {
	at, ok := waits[d]
	if !ok {
		at = s.now().Add(dependencyWait)
		waits[d] = at
	}
	s.mu.Lock()
	task := d.cfg.Oneshot // a config reload changes it under the lock
	s.mu.Unlock()
	err := s.waitReady(context.Background(), s.configuredAs(d), name, prerequisiteSince(opt), max(at.Sub(s.now()), 0), readyWait{patient: opt.automatic(), still: still})
	if err == nil || errors.Is(err, errStartWithdrawn) {
		return err
	}
	msg := fmt.Sprintf("dependency %s did not become ready: %v", name, err)
	if f, ok := errors.AsType[*waitFailure](err); ok && task {
		msg = fmt.Sprintf("dependency %s failed: %s", f.name, f.reason)
	}
	s.failStart(p, token, msg)
	return errors.New(msg)
}

// dependency is how reserveDependency left a dependency: the start that
// needs it withdrawn, gone from the config (p nil), a task done or failed
// in a run since the request, or reserved with token, under its name then.
type dependency struct {
	withdrawn  bool
	p          *proc
	name       string
	task, done bool
	failed     string // why a task's run since the request failed
	token      int
}

// reserveDependency reserves, for the start of dependent with token, a
// start of dependency p with a fresh round of automatic restarts, as Start
// does, unless it is a task whose run since the request already ended
// (done or failed); one lock covers both, so a run that ends in between is
// not repeated, and it is the lock that checks that the dependent's start
// is still under way, so a Stop of it or the daemon's end first leaves the
// dependency alone.
func (s *Supervisor) reserveDependency(dependent *proc, token int, p *proc, since time.Time) dependency {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.awaitHandoffLocked()
	if !s.currentLocked(dependent, token) {
		return dependency{withdrawn: true}
	}
	name := p.cfg.Name
	if s.procs[name] != p || p.removed {
		// Removed from the config: a server added again under its name
		// since is the dependency now.
		q := s.procs[name]
		if q == nil || q.removed {
			return dependency{name: name}
		}
		p = q
	}
	if old := s.survivorLocked(name); old != nil {
		return dependency{p: p, name: name, task: p.cfg.Oneshot, failed: groupSurvivedError{pgid: s.endings[old].pgid}.Error()}
	}
	if task := p.cfg.Oneshot; task && p.live() == nil && !p.settledAt.Before(since) {
		switch taskStateLocked(p, since) {
		case taskDone:
			return dependency{p: p, name: name, task: true, done: true}
		case taskFailed:
			return dependency{p: p, name: name, task: true, failed: cmp.Or(p.note, string(p.status()))}
		case taskPending:
			// Under way or on its way: reserved below, and waited for.
		}
	}
	p.retries = 0
	s.transitionLocked(p, evRequest{req: startRequest{trigger: triggerStart, at: since}, after: s.startAfterRunLocked(p, since)})
	return dependency{p: p, name: name, task: p.cfg.Oneshot, token: p.startSeq}
}

// depsLocked returns the servers p's start with opt waits for: those p
// depends on, also through them, in the order they start, or for an
// automatic restart, which starts none of them, p's direct prerequisites.
// They are the definition's, so a temporary server shares its origin's
// dependencies.
func (s *Supervisor) depsLocked(p *proc, opt StartOptions) []*proc {
	names := p.cfg.DependsOn
	if !opt.automatic() {
		names = s.cfg.WithDeps(names)
	}
	var deps []*proc
	for _, name := range names {
		if q := s.procs[name]; q != nil {
			deps = append(deps, q)
		}
	}
	return deps
}

// startAfterRunLocked reports whether a start of p asked for now comes
// after the end of its live run, which ended on its own: its process has
// ended (also before wait has recorded it), so wait runs the start once it
// has recorded the exit. A task's run that ended at or after since
// (non-zero for a dependency or a start asked for together with others)
// serves the start instead. A stopping server starts again through its
// own path in wait.
func (s *Supervisor) startAfterRunLocked(p *proc, since time.Time) bool {
	if p.live() == nil || s.requestedExitLocked(p) || p.stopping() != nil {
		return false
	}
	if p.cfg.Oneshot && !since.IsZero() {
		// Ordered by wait's record of the end, which becomes the run's
		// settledAt: a request from before it shares the run.
		at, ok := exitRecordedLocked(p)
		return ok && at.Before(since)
	}
	return processEndedLocked(p)
}

// startRequest is a start asked for: what asked for it ("" for an
// automatic restart, which keeps its round's trigger) and when.
type startRequest struct {
	trigger string
	at      time.Time
}

// current reports whether token is still p's start under way.
func (s *Supervisor) current(p *proc, token int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.awaitHandoffLocked()
	return s.currentLocked(p, token)
}

// currentLocked is current with s.mu held. No start is current once
// starts are refused (startsRefusedLocked).
func (s *Supervisor) currentLocked(p *proc, token int) bool {
	return !s.startsRefusedLocked() && !p.removed && s.procs[p.cfg.Name] == p && p.startingWith(token)
}

// RefuseStarts ends every start from now on, as the shutdown does once it
// begins: the shutdown route calls it before it answers, so no process
// starts after a shutdown was accepted, whichever route asked for it.
func (s *Supervisor) RefuseStarts() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.shutdownAccepted = true
}

// startsRefusedLocked reports whether no server may be made wanted or
// starting: the daemon is closing (shutting down or handing its servers
// over) or its shutdown was accepted. It is the one check of every route
// to a start: Start (also of a dependency, a kill action's thenStart and
// a restore), a restart and its start, ApplyStarting, a pending automatic
// restart, a schedule and a file watch; they refuse with errShuttingDown
// where they answer a caller. A Stop is still accepted.
func (s *Supervisor) startsRefusedLocked() bool {
	return s.closing || s.shutdownAccepted
}

// settleStart ends p's start under way with token as failed with status
// and note, when it is still current: a launch that returned without a
// process. One that a Stop, a newer start or the daemon's end replaced is
// left to them, and during an upgrade in place the next daemon goes on
// with it.
func (s *Supervisor) settleStart(p *proc, token int, status Status, note string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.currentLocked(p, token) {
		s.transitionLocked(p, evLaunchFailed{status: status, note: note})
	}
}

// failStart reports a failed start, unless a newer start or a Stop took
// over, or startOne itself failed and reported it.
func (s *Supervisor) failStart(p *proc, token int, msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.startingWith(token) {
		s.transitionLocked(p, evLaunchFailed{status: Crashed, note: msg})
	}
}

// startOne launches p while token is its start under way. It holds p
// itself, so a rename during the preflight does not end the start.
func (s *Supervisor) startOne(p *proc, opt StartOptions, token int) (err error) {
	// Every way out that leaves this start under way without a process,
	// an error or a panic among them, ends it as failed, so the server is
	// neither left starting nor wanted for a start that will not come.
	defer func() {
		if v := recover(); v != nil {
			// The lock may be this goroutine's: settle once it is free.
			go s.settleStart(p, token, Crashed, fmt.Sprintf("failed to start: %v", v))
			panic(v)
		}
		if errors.Is(err, errPrerequisiteUnready) {
			return // startWhenReady waits for it again
		}
		note := "the start ended before its process did"
		if err != nil {
			note = err.Error()
		}
		s.settleStart(p, token, Crashed, note)
	}()
	s.mu.Lock()
	if p.live() != nil {
		s.mu.Unlock()
		return nil
	}
	s.awaitHandoffLocked()
	if !s.currentLocked(p, token) {
		s.mu.Unlock()
		return nil
	}
	name := p.cfg.Name
	if opt.trigger != "" {
		p.trigger = opt.trigger
	}
	if ending := s.endingLocked(name); ending != nil {
		// The leader has exited, but a Stop is still ending the rest of its
		// group (also one of a server of this name removed and added again),
		// which may hold the port; start once it is gone.
		p.note = "waiting for the previous process to exit"
		pgid := s.endings[ending].pgid
		s.changedLocked()
		s.mu.Unlock()
		left := s.groupLeft(ending, pgid)
		if !s.current(p, token) {
			return nil
		}
		if left != nil {
			// Never next to a group that outlived SIGKILL.
			return left
		}
		return s.startOne(p, opt, token)
	}
	sv := p.cfg
	shell := s.cfg.Shell
	prepend := s.cfg.PathPrepend
	globalEnv := s.cfg.Env
	release := s.release
	published := s.publishedPort
	// Counted until the launch is decided under the lock again (and also
	// after a panic, when that lock may be held), so an upgrade never
	// hands over while a process is about to start.
	p.preflights.Add(1)
	p.preflightToken.Store(int64(token))
	defer p.preflights.Add(-1)
	s.mu.Unlock()

	if sv.Port > 0 && release != nil {
		release(sv.Port)
	}
	if sv.Port > 0 && s.sys.portInUse(sv.Port) {
		s.mu.Lock()
		recent := !p.exitedAt.IsZero() && time.Since(p.exitedAt) < 10*time.Second
		s.mu.Unlock()
		// A server that just exited may need a moment to release its port.
		for i := 0; recent && i < 30 && s.sys.portInUse(sv.Port); i++ {
			time.Sleep(100 * time.Millisecond)
		}
	}
	// The release can take a while, and a rename meanwhile does not end the
	// start: a container is the server's under the name it has now.
	s.mu.Lock()
	name = p.cfg.Name
	s.mu.Unlock()
	if sv.Port > 0 && s.sys.portInUse(sv.Port) && !composeOwnsPort(name, sv.Cmd, sv.Port, published) {
		// Start never ends another process: the server is blocked, showing
		// the holder, which a client may free through the kill action.
		owner, found := ports.Owner(context.Background(), sv.Port)
		if found {
			owner.Start = s.sys.processStart(owner.PID)
		}
		s.mu.Lock()
		s.awaitHandoffLocked()
		if !s.currentLocked(p, token) {
			s.mu.Unlock()
			return nil
		}
		note := fmt.Sprintf("port %d is already in use", sv.Port)
		if found {
			p.external = &owner
			note = fmt.Sprintf("port %d is used by %s (pid %d)", sv.Port, owner.Command, owner.PID)
		}
		s.transitionLocked(p, evLaunchFailed{status: Blocked, note: note})
		s.mu.Unlock()
		return fmt.Errorf("%w: %s", ErrPortBusy, note)
	}

	if st, err := os.Stat(sv.Dir); err != nil || !st.IsDir() {
		msg := "directory not found: " + paths.ShortenHome(sv.Dir)
		s.mu.Lock()
		s.awaitHandoffLocked()
		if !s.currentLocked(p, token) {
			s.mu.Unlock()
			return nil
		}
		s.transitionLocked(p, evLaunchFailed{status: Crashed, note: msg})
		s.mu.Unlock()
		fmt.Fprintf(p.logs, "\r\n\x1b[31m%s\x1b[0m\r\n", msg)
		return errors.New(msg)
	}

	base := s.env.get()
	env := launchEnv(base, sv, prepend, globalEnv)
	shellPath := lookPath(shell, lookupEnv(env, "PATH"))
	script := strings.ReplaceAll(sv.Cmd, "{PORT}", strconv.Itoa(sv.Port))
	tool, choice := projectTools(sv, env, shellPath, keptKeys(sv, globalEnv))
	argv := append(slices.Clone(tool.prefix), shellPath, "-c", umaskScript(sv.Umask)+tool.script+script)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = sv.Dir
	cmd.Env = mergeEnv(env, tool.env)

	s.mu.Lock()
	s.awaitHandoffLocked()
	// Preflight can take seconds (port release, shell environment);
	// a Stop, a newer start or the shutdown in the meantime wins, and the
	// phase already says so. A prerequisite that is no longer ready sends
	// the start back to wait for it: this is the check every launch passes,
	// under the lock that launches the process.
	if !s.currentLocked(p, token) {
		s.mu.Unlock()
		return nil
	}
	if s.unreadyPrerequisiteLocked(p, opt) != nil {
		s.mu.Unlock()
		return errPrerequisiteUnready
	}
	size := &pty.Winsize{Cols: p.cols, Rows: p.rows}
	stamp := time.Now().Format("15:04:05")
	fmt.Fprintf(p.logs, "\r\n\x1b[2m── %s  %s ──\x1b[0m\r\n\x1b[2m$ %s\x1b[0m\r\n", stamp, "start", script)
	if tool.name != "" {
		fmt.Fprintf(p.logs, "\x1b[2m(in the %s environment)\x1b[0m\r\n", tool.name)
	}
	if tool.note != "" {
		fmt.Fprintf(p.logs, "\x1b[33m%s\x1b[0m\r\n", tool.note)
	}
	// Watched before the process starts, so its first lines are seen;
	// ready_log was checked when the config loaded.
	// Its wait for that line counts from the run's start.
	p.logReady.Store(false)
	launched := time.Now()
	installReadyLog(p, sv.ReadyLog, nil, launched)
	f, leader, err := s.sys.startInTerminal(cmd, size)
	if err != nil {
		installReadyLog(p, "", nil, time.Time{})
		s.transitionLocked(p, evLaunchFailed{status: Crashed, note: "failed to start: " + err.Error()})
		s.mu.Unlock()
		return err
	}
	f = pollableTerminal(f)
	p.gen++
	gen := p.gen
	r := &run{pid: leader.pid(), process: leader, pty: f, done: make(chan struct{}), copied: make(chan struct{})}
	r.pidStart = s.sys.processStart(r.pid)
	r.reader = newOutputReader(f, p.logs)
	s.transitionLocked(p, evLaunched{run: r})
	p.running = sv
	p.runningEnv = slices.Clone(env)
	p.runningShell = shell
	p.runningTool = tool.name
	p.launch = &launchInputs{Base: slices.Clone(base), Path: slices.Clone(prepend), Env: maps.Clone(globalEnv), Detect: choice.key()}
	p.detected = nil
	p.listenPorts = nil
	p.listenHost = ""
	p.missingSince = time.Time{}
	p.exposure, p.kind = "", ""
	p.note = ""
	p.startedAt = launched
	p.readyAt = time.Time{}
	p.hasExit = false
	p.external = nil
	p.listening = false
	p.hist.reset()
	s.changedLocked()
	s.saveLocked()
	s.mu.Unlock()

	go func() {
		defer close(r.copied)
		r.reader.run()
	}()
	go s.wait(p, r, gen)
	go s.watchReady(name, p, gen)
	return nil
}
