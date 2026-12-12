package supervisor

import (
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/padmk/portside/internal/config"
)

// Handoff describes a live server that a daemon passes to the binary it
// re-executes in its own process. The server keeps running: the process
// stays this daemon's child and its terminal's descriptor stays open across
// the exec, so the new daemon only has to take both over.
type Handoff struct {
	Name     string `json:"name"`
	PID      int    `json:"pid"`
	PIDStart string `json:"pidStart"`
	// PTY is the descriptor number of the terminal's controlling side.
	PTY         int `json:"pty"`
	pty         *os.File
	Config      config.Server `json:"config"` // what the process was started with
	Env         []string      `json:"env"`
	Shell       string        `json:"shell"`
	Tool        string        `json:"tool,omitempty"`   // version manager the process runs under
	Launch      *launchInputs `json:"launch,omitempty"` // what Env was built from
	Status      Status        `json:"status"`
	Note        string        `json:"note,omitempty"`
	Want        bool          `json:"want"`
	Retries     int           `json:"retries"`
	StartedAt   time.Time     `json:"startedAt"`
	ReadyAt     time.Time     `json:"readyAt"`
	ListenHost  string        `json:"listenHost,omitempty"`
	ListenPorts []int         `json:"listenPorts,omitempty"`
	// LogReady says whether a line matched the server's ready_log (nil from
	// a daemon before it). A server whose wait for that line is still under
	// way is never handed over, so false means the wait expired.
	LogReady *bool `json:"logReady,omitempty"`
	// LogLine is the unfinished line a v0.12.2 daemon carried for a server
	// still waiting for its ready_log line; only legacyReadyLine reads it.
	LogLine []byte `json:"logLine,omitempty"`
	// MissingSince is when a running server stopped answering, so its lost
	// readiness stays reported.
	MissingSince time.Time `json:"missingSince,omitzero"`
	Cols         uint16    `json:"cols"`
	Rows         uint16    `json:"rows"`
	// Next is the start asked for after the process ended (also before
	// it was reaped), while its output still drained: the new daemon runs
	// it. StartAfterExit says the same for a daemon before Next.
	Next           *HandoffStart `json:"next,omitempty"`
	StartAfterExit bool          `json:"startAfterExit,omitempty"`
}

// HandoffStart is a start request in a handoff: what asked for it and
// when.
type HandoffStart struct {
	Trigger string    `json:"trigger,omitempty"`
	At      time.Time `json:"at"`
}

// next returns the start h asks for after its run, nil for none; a daemon
// before Next only said that there was one.
func (h Handoff) next() *startRequest {
	switch {
	case h.Next != nil:
		return &startRequest{trigger: h.Next.Trigger, at: h.Next.At}
	case h.StartAfterExit && h.Want:
		return &startRequest{trigger: triggerStart} // when, it did not say
	}
	return nil
}

// PrepareHandoff refuses new launches and returns every live server, or
// refuses the handoff while something would not survive the exec (see
// handoffBlockerLocked). KeepTerminalsOnExec then keeps the terminals open
// across exec; CancelHandoff resumes launches when the exec fails.
func (s *Supervisor) PrepareHandoff() ([]Handoff, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return nil, errShuttingDown
	}
	if err := s.handoffBlockerLocked(time.Now()); err != nil {
		return nil, err
	}
	// The state file keeps the process groups for orphan recovery, in case
	// the new binary does not take them over.
	s.saveLocked()
	s.closing = true
	s.handoff = true
	var out []Handoff
	for _, name := range s.order {
		p := s.procs[name]
		if p == nil || p.live() == nil {
			continue
		}
		r := p.live()
		// No wait for a ready_log line is under way (see above), so this
		// no longer changes: read under the log's lock, a line the matcher
		// saw before the wait ended counts, and any later one does not.
		var logReady bool
		p.logs.Locked(func() { logReady = p.logReady.Load() })
		out = append(out, Handoff{
			Name: name, PID: r.pid, PIDStart: r.pidStart, pty: r.pty,
			Config: p.running, Env: slices.Clone(p.runningEnv), Shell: p.runningShell, Tool: p.runningTool, Launch: p.launch,
			Status: p.status(), Note: p.note, Want: p.wanted(), Retries: p.retries,
			StartedAt: p.startedAt, ReadyAt: p.readyAt,
			ListenHost: p.listenHost, ListenPorts: slices.Clone(p.listenPorts),
			Cols: p.cols, Rows: p.rows, LogReady: &logReady, MissingSince: p.missingSince,
			StartAfterExit: p.next() != nil,
		})
		if next := p.next(); next != nil {
			out[len(out)-1].Next = &HandoffStart{Trigger: next.trigger, At: next.at}
		}
	}
	return out, nil
}

// handoffBlockerLocked returns why an upgrade in place has to wait at now,
// naming the server and what it is doing so the client can say so and try
// again, or nil. Each of these would be cut short or lost by the exec:
//
//   - a stop under way, until every process of its group has exited;
//   - a process group still present after SIGKILL (ending.survived);
//   - the end of the processes a leader that exited on its own left
//     behind, once wait has reaped the leader, also while the run's last
//     output drains: the exec would cut it short before SIGKILL, and the
//     next daemon could no longer tie the group to the server (a zombie
//     leader is handed over, and the next daemon's wait ends them);
//   - a start under way between its checks and its launch (the port
//     release, the shell environment), or being launched (a start that a
//     Stop or a newer start replaced launches nothing);
//   - a ready_log line still awaited within readyLogTimeout, which could
//     slip between the two daemons.
//
// A server waiting for its dependencies holds nothing up: it has no
// process, and the next daemon decides about its start again.
func (s *Supervisor) handoffBlockerLocked(now time.Time) error {
	var reasons []string
	for _, e := range s.endings {
		switch {
		case e.survived:
			reasons = append(reasons, fmt.Sprintf("process group %d of %s is still present after SIGKILL; stop %s again, or try again once the group has ended", e.pgid, e.name, e.name))
		case !e.orphans:
			reasons = append(reasons, fmt.Sprintf("%s is stopping; try again once every process it started has exited", e.name))
		case e.reaped:
			reasons = append(reasons, fmt.Sprintf("the processes %s left behind are being ended; try again in a few seconds", e.name))
		}
	}
	if len(reasons) > 0 {
		slices.Sort(reasons)
		return errors.New(reasons[0])
	}
	for _, name := range s.order {
		p := s.procs[name]
		switch {
		case p == nil:
		case p.preflights.Load() > 0 && p.startingWith(int(p.preflightToken.Load())):
			return fmt.Errorf("%s is starting (freeing its port, reading its environment); try again in a moment", name)
		case p.stopping() != nil:
			return fmt.Errorf("%s is stopping; try again once it has stopped", name)
		case awaitingReadyLogLocked(p, now):
			return fmt.Errorf("%s is waiting for a line matching %s (for up to %s after its start); try again once it is running or that wait has ended", name, p.running.ReadyLog, readyLogTimeoutText())
		}
	}
	return nil
}

// CancelHandoff resumes normal operation after a failed exec.
func (s *Supervisor) CancelHandoff() {
	s.mu.Lock()
	s.closing = false
	s.handoff = false
	s.handoffEnd.Broadcast()
	s.changedLocked()
	s.mu.Unlock()
}

// KeepTerminalsOnExec keeps the terminals of hs open across exec and records
// their descriptor numbers, or (keep false) lets exec close them again. It
// takes no supervisor lock, so a caller holding syscall.ForkLock can use it.
func KeepTerminalsOnExec(hs []Handoff, keep bool) error {
	for i := range hs {
		fd, err := KeepOnExec(hs[i].pty, keep)
		if err != nil && keep {
			return fmt.Errorf("%s: terminal: %w", hs[i].Name, err)
		}
		hs[i].PTY = fd
	}
	return nil
}

// KeepOnExec keeps f open across exec, or lets exec close it again, and
// returns its descriptor number. Unlike f.Fd() it leaves the blocking mode
// alone: that mode belongs to the open file, which a listener or terminal
// still in use shares. Any process started while f is kept open inherits
// it, so callers hold syscall.ForkLock until the exec.
func KeepOnExec(f *os.File, keep bool) (int, error) {
	rc, err := f.SyscallConn()
	if err != nil {
		return 0, err
	}
	var num int
	var opErr error
	err = rc.Control(func(fd uintptr) {
		num = int(fd)
		flag := unix.FD_CLOEXEC
		if keep {
			flag = 0
		}
		_, opErr = unix.FcntlInt(fd, unix.F_SETFD, flag)
	})
	if err != nil {
		return 0, err
	}
	return num, opErr
}

// Adopt takes over servers handed off by the daemon this process replaced.
// Call it before Recover, which saves the state and stops adopted servers
// that are no longer configured. It returns the names it adopted.
//
// It first checks every handed-off terminal and process, then installs
// all of them in one step under the lock. Their observers (each run's
// output reader, exit wait and readiness checks) start only in Recover, or
// in Shutdown after a Recover that does not restore: no exit, readiness
// or restart decision of one run sees the others half taken over, and the
// start asked for after a run that has ended waits for Recover, or does
// not happen when a stop came during the upgrade. A run that fails its
// check is skipped with a log line: Recover then ends its process group
// and restores it as after a crash.
func (s *Supervisor) Adopt(hs []Handoff) []string {
	var taken []inherited
	var exited []Handoff
	names, ptys := map[string]bool{}, map[int]bool{}
	for _, h := range hs {
		// Each server and terminal once: a second claim on either is not
		// one this daemon can tell apart from the first.
		if names[h.Name] || (h.PTY > 2 && ptys[h.PTY]) {
			log.Printf("handoff: %s: a second entry for its name or terminal; recovering it as after a crash", h.Name)
			continue
		}
		names[h.Name], ptys[h.PTY] = true, true
		in, gone, err := s.inheritRun(h)
		switch {
		case gone:
			exited = append(exited, h)
		case err != nil:
			log.Printf("handoff: %s: %v; recovering it as after a crash", h.Name, err)
		default:
			taken = append(taken, in)
		}
	}

	s.mu.Lock()
	s.upgraded = true
	s.handedOver = map[string]bool{}
	// Temporary copies survive an upgrade in place (not a cold start), with
	// what hooks knew about them.
	s.restoreTemporaryLocked(s.previous.Temporary)
	copies := map[string]exitState{}
	for _, t := range s.previous.Temporary {
		if p := s.procs[t.Name]; p != nil && p.temp != nil {
			copies[t.Name] = s.previous.Servers[t.Name]
		}
	}
	s.restoreHistoryLocked(copies)
	for _, h := range exited {
		s.exitedDuringHandoffLocked(h)
	}
	var adopted []string
	for _, in := range taken {
		observe, ok := s.installLocked(in)
		if !ok {
			in.pty.Close()
			continue
		}
		s.observers = append(s.observers, observe)
		adopted = append(adopted, in.h.Name)
		s.handedOver[in.h.Name] = true
	}
	s.changedLocked()
	s.mu.Unlock()
	return adopted
}

// observeAdoptedLocked returns what starts the observers of the adopted
// runs, once.
func (s *Supervisor) observeAdoptedLocked() func() {
	observers := s.observers
	s.observers = nil
	return func() {
		for _, observe := range observers {
			observe()
		}
	}
}

// inherited is a handed-off run whose terminal and process were checked.
type inherited struct {
	h        Handoff
	pty      *os.File
	process  process
	pidStart string // the leader's start time as this daemon reads it
}

// inheritRun checks h's terminal and process. gone reports a process that
// exited before this daemon could take it over.
func (s *Supervisor) inheritRun(h Handoff) (in inherited, gone bool, err error) {
	f, err := s.inheritTerminal(h)
	if err != nil {
		gone = h.PID > 1 && h.PIDStart != "" && !s.sys.sameStart(h.PID, h.PIDStart)
		return inherited{}, gone, err
	}
	handle, err := s.sys.findProcess(h.PID)
	if err != nil {
		f.Close()
		return inherited{}, false, err
	}
	// Saved by an older daemon perhaps in its own locale; keep the C
	// locale text that this one compares.
	pidStart := h.PIDStart
	if now := s.sys.processStart(h.PID); now != "" {
		pidStart = now
	}
	return inherited{h: h, pty: f, process: handle, pidStart: pidStart}, false, nil
}

// installLocked makes in's run the live run of its server and returns what
// starts its observers, or false when the server already runs. It calls
// nothing outside the supervisor, so Adopt installs every run in one step.
func (s *Supervisor) installLocked(in inherited) (func(), bool) {
	h := in.h
	p := s.procs[h.Name]
	if p == nil {
		// Removed from the config meanwhile: take it over to stop it.
		p = &proc{cfg: h.Config, logs: newLogBuffer(s.logDir, h.Name), removed: true}
		s.procs[h.Name] = p
		s.order = append(s.order, h.Name)
		s.adoptedRemoved = append(s.adoptedRemoved, h.Name)
	}
	if p.live() != nil {
		return nil, false
	}
	p.gen++
	gen := p.gen
	logReady, pending, waits := adoptedReadyLog(h)
	p.logReady.Store(logReady)
	if waits {
		installReadyLog(p, h.Config.ReadyLog, pending, h.StartedAt)
	} else {
		installReadyLog(p, "", nil, time.Time{})
	}
	r := &run{pid: h.PID, pidStart: in.pidStart, process: in.process, pty: in.pty, done: make(chan struct{}), copied: make(chan struct{})}
	r.reader = newOutputReader(in.pty, p.logs)
	// A server is wanted while it runs; a stop under way blocked the
	// upgrade.
	s.transitionLocked(p, evAdopt{run: r, ready: h.Status == Running, next: h.next()})
	p.running = h.Config
	p.runningEnv = h.Env
	p.runningShell = h.Shell
	p.runningTool = h.Tool
	p.launch = h.Launch
	p.detected = nil
	p.note = h.Note
	p.retries = h.Retries
	p.startedAt = h.StartedAt
	p.readyAt = h.ReadyAt
	p.listenHost = h.ListenHost
	p.listenPorts = h.ListenPorts
	if h.Cols > 0 && h.Rows > 0 {
		p.cols, p.rows = h.Cols, h.Rows
	}
	p.missingSince = h.MissingSince
	p.hasExit = false
	p.external = nil
	p.listening = false
	p.hist.reset()
	return func() {
		go func() {
			defer close(r.copied)
			r.reader.run()
		}()
		go s.wait(p, r, gen)
		go s.watchReady(h.Name, p, gen)
	}, true
}

// adoptedReadyLog says whether h's ready_log line already matched and
// whether the run still waits for it (waits), going on matching from the
// unfinished line pending. A daemon that did not say had let the server
// count as ready. This daemon never hands over a run that still waits; a
// v0.12.2 daemon did (see legacyReadyLine).
func adoptedReadyLog(h Handoff) (logReady bool, pending []byte, waits bool) {
	if h.LogReady == nil || *h.LogReady {
		return true, nil, false
	}
	if h.Config.ReadyLog == "" || readyLogExpired(h.StartedAt, time.Now()) {
		return false, nil, false
	}
	return false, legacyReadyLine(h), true
}

// legacyReadyLine is the unfinished output line a v0.12.2 daemon handed
// over for a server still waiting for its ready_log line: the only reader
// of Handoff.LogLine.
func legacyReadyLine(h Handoff) []byte {
	return slices.Clone(h.LogLine)
}

// exitedDuringHandoffLocked records a handed-off server whose process exited
// before this daemon could take it over: the daemon it replaced reaped it,
// so its exit code is unknown and it counts as a crash. Recover restarts
// it when its restart policy says so; otherwise on_crash reports it. A
// task is not a crash then (see taskEndedInHandoffLocked).
func (s *Supervisor) exitedDuringHandoffLocked(h Handoff) {
	p := s.procs[h.Name]
	if p == nil || p.live() != nil {
		return // no longer configured, or already running
	}
	if s.handoffExited == nil {
		s.handoffExited = map[string]bool{}
	}
	s.handoffExited[h.Name] = true
	if next := h.next(); next != nil {
		// Started again after it ended, before the upgrade: Recover runs it.
		log.Printf("handoff: %s exited before the upgrade and was started again", h.Name)
		p.note = ""
		s.handoffRestarts = append(s.handoffRestarts, handoffRestart{name: h.Name, req: next})
		s.changedLocked()
		return
	}
	if h.Config.Oneshot {
		s.taskEndedInHandoffLocked(p, h)
		s.changedLocked()
		return
	}
	log.Printf("handoff: %s exited during the upgrade", h.Name)
	s.transitionLocked(p, evSettle{status: Crashed})
	p.note = "exited during the upgrade"
	p.hasExit = false
	p.exitedAt = time.Now()
	p.retries = h.Retries
	if p.exitedAt.Sub(h.StartedAt) > time.Minute {
		p.retries = 0 // as backoffLocked: a long run ends the round
	}
	fmt.Fprintf(p.logs, "\r\n\x1b[31m── %s  exited during the upgrade ──\x1b[0m\r\n", p.exitedAt.Format("15:04:05"))
	if h.Want && p.cfg.Restart != config.RestartNo && p.retries < maxRetries {
		// Recover restarts it as one more restart of the round.
		p.retries++
		s.handoffRestarts = append(s.handoffRestarts, handoffRestart{name: h.Name})
	} else {
		s.reportCrashLocked(p, nil, p.exitedAt.Sub(h.StartedAt))
	}
	s.changedLocked()
}

// handoffRestart is a server Recover starts after it exited during an
// upgrade in place: the start asked for after its run, with its trigger
// and time, or nil for an automatic restart, which goes on with its round.
type handoffRestart struct {
	name string
	req  *startRequest
}

// inheritTerminal checks that the handed-off descriptor is a terminal and
// the process is the one that was started, and keeps the descriptor away
// from processes this daemon starts later.
func (s *Supervisor) inheritTerminal(h Handoff) (*os.File, error) {
	if h.PTY <= 2 || h.PID <= 1 || h.PIDStart == "" {
		return nil, errors.New("incomplete handoff")
	}
	var st syscall.Stat_t
	if err := syscall.Fstat(h.PTY, &st); err != nil {
		return nil, fmt.Errorf("terminal descriptor %d: %w", h.PTY, err)
	}
	// Whatever it is, no process this daemon starts inherits it.
	syscall.CloseOnExec(h.PTY)
	if st.Mode&syscall.S_IFMT != syscall.S_IFCHR {
		return nil, fmt.Errorf("descriptor %d is not a terminal", h.PTY)
	}
	// Non-blocking, so Go's poller serves it and closing it ends its
	// reader's read (see pollableTerminal).
	_ = syscall.SetNonblock(h.PTY, true)
	f := os.NewFile(uintptr(h.PTY), "pty-"+h.Name)
	if !s.sys.sameStart(h.PID, h.PIDStart) {
		f.Close()
		return nil, fmt.Errorf("process %d is gone", h.PID)
	}
	return f, nil
}

// awaitHandoffLocked waits while an upgrade in place is under way: it
// either replaces this process, or fails and lets a start in preflight go
// on instead of giving it up.
func (s *Supervisor) awaitHandoffLocked() {
	for s.closing && s.handoff {
		s.handoffEnd.Wait()
	}
}
