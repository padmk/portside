package supervisor

import (
	"cmp"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"

	"github.com/padmk/portside/internal/config"
)

// modelTB is what the model harnesses need of a test: a *testing.T or a
// *rapid.T.
type modelTB interface {
	Helper()
	Fatal(args ...any)
	Fatalf(format string, args ...any)
}

// fakeWorld is the process table and the clock that the daemons of one
// model run share (see model_test.go). Its processes are leaders of their
// own group with a real terminal, whose process side the world holds open
// while a member of the group lives; they exit only when the test or a
// signal says so, and their pids lie above every system's pid range, so a
// signal that reached the real kernel would find no such group. A process
// of a server the test gave a port listens on that real loopback port while
// its leader lives, so readiness probes find it as they would the server.
// Its timers fire only when the test advances the clock.
type fakeWorld struct {
	mu       sync.Mutex
	now      time.Time
	lastPID  int
	procs    map[int]*fakeProc
	timers   []*fakeTimer
	timerSeq int
	// daemon is the daemon that owns the processes now: an upgrade in
	// place hands them to the next one, and the replaced daemon's waits
	// never return, as it no longer exists.
	daemon int
	// launches counts the processes started per server directory;
	// violations collects what broke an invariant the moment it happened.
	launches   map[string]int
	violations []string
	// onLookup, when set, runs as a supervisor asks whether a process is a
	// zombie, before the answer, so a test can let other goroutines move.
	onLookup func(p *fakeProc)
	// busy are ports a test says something listens on.
	busy map[int]bool
	// ports are the ports the processes started in a directory listen on,
	// except the next one while the directory is deaf (a run that never
	// gets ready); unlistened is when a process of the directory last
	// stopped listening.
	ports      map[string]int
	deaf       map[string]bool
	unlistened map[string]time.Time
	// onSpawn, when set, checks a process about to start in dir, under mu,
	// before the world has it; what it returns is a violation.
	onSpawn func(dir string) string
	// onExitWait, when set, runs as a supervisor begins to wait for the
	// leader pid's exit; onSameStart as it checks pid's identity. Both run
	// without mu, so they may block or look at a supervisor.
	onExitWait  func(pid int)
	onSameStart func(pid int)
	// over refuses every start: the run is being cleaned up.
	over bool
	// events numbers what happens in the world in order: leader exits
	// here, and whatever else a test counts with it (nextLocked).
	events int
}

// nextLocked returns the number of the next event.
func (w *fakeWorld) nextLocked() int {
	w.events++
	return w.events
}

type fakeProc struct {
	pid   int
	dir   string // the server's directory, which tells servers apart
	stamp string
	tty   *os.File // the terminal's process side; nil once the group is gone
	// leader is true until the leader exits; orphan while a member that
	// holds the terminal outlives it (it ignores SIGTERM, not SIGINT).
	leader, orphan bool
	// slow leaders take their time after SIGINT: they exit once released.
	slow, interrupted bool
	// stuck leaders ignore every signal, SIGKILL too, as a process stuck
	// in the kernel does; they exit once released.
	stuck bool
	code  int
	// exited is closed when the leader exits; reapable once the kernel
	// lets wait reap it (a zombie until then), reaped once it has.
	exited          chan struct{}
	reapable        chan struct{}
	reaped          bool
	owner           int
	exitedAt, start time.Time
	exitEvent       int // the world's event number of the leader's exit
	// ln listens on port while the leader lives, unless the test made it
	// stop; nil while the process listens nowhere.
	ln   net.Listener
	port int
}

type fakeTimer struct {
	at     time.Time
	seq    int
	daemon int
	f      func()
}

func newFakeWorld() *fakeWorld {
	return &fakeWorld{
		now:      time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC),
		lastPID:  1 << 24, // above Linux's pid_max (1<<22) and macOS's 99999
		procs:    map[int]*fakeProc{},
		launches: map[string]int{},
		ports:    map[string]int{}, deaf: map[string]bool{}, unlistened: map[string]time.Time{},
	}
}

func (w *fakeWorld) clock() time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.now
}

func (w *fakeWorld) violate(format string, args ...any) {
	w.violations = append(w.violations, fmt.Sprintf(format, args...))
}

// liveLocked returns the process of the server in dir whose leader still
// runs, or nil.
func (w *fakeWorld) liveLocked(dir string) *fakeProc {
	for _, p := range w.procs {
		if p.leader && p.dir == dir {
			return p
		}
	}
	return nil
}

// liveGroupLocked returns a process of the server in dir whose group still
// has a member (its leader, or one holding its terminal), or nil.
func (w *fakeWorld) liveGroupLocked(dir string) *fakeProc {
	for _, p := range w.procs {
		if p.dir == dir && (p.leader || p.orphan) {
			return p
		}
	}
	return nil
}

// listenLocked makes p listen on port on loopback, accepting and closing
// every connection, as a server that is up does.
func (w *fakeWorld) listenLocked(p *fakeProc, port int) {
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		w.violate("pid %d could not listen on port %d: %v", p.pid, port, err)
		return
	}
	p.ln, p.port = ln, port
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
}

// unlistenLocked closes p's listener, if it has one.
func (w *fakeWorld) unlistenLocked(p *fakeProc) {
	if p.ln == nil {
		return
	}
	_ = p.ln.Close()
	p.ln = nil
	w.unlistened[p.dir] = time.Now()
}

// exitLocked ends p's leader with code. With release, the zombie is
// reapable at once; otherwise the test lets wait reap it later.
func (w *fakeWorld) exitLocked(p *fakeProc, code int, release bool) {
	if !p.leader {
		return
	}
	p.leader, p.code, p.exitedAt, p.exitEvent = false, code, w.now, w.nextLocked()
	w.unlistenLocked(p)
	close(p.exited)
	if release {
		close(p.reapable)
	}
	w.closeIfGoneLocked(p)
}

// reapableLocked lets wait reap p's zombie.
func (w *fakeWorld) reapableLocked(p *fakeProc) {
	select {
	case <-p.reapable:
	default:
		close(p.reapable)
	}
}

func (w *fakeWorld) closeIfGoneLocked(p *fakeProc) {
	if !p.leader && !p.orphan && p.tty != nil {
		_ = p.tty.Close()
		p.tty = nil
	}
}

// handoff gives the processes to the next daemon and forgets the timers of
// the one it replaces, as exec would.
func (w *fakeWorld) handoff() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.daemon++
	for _, p := range w.procs {
		p.owner = w.daemon
	}
	w.timers = slices.DeleteFunc(w.timers, func(t *fakeTimer) bool { return t.daemon != w.daemon })
	return w.daemon
}

// nextTimer removes and returns the earliest timer of the current daemon
// due by until, advancing the clock to it, or nil.
func (w *fakeWorld) nextTimer(until time.Time) *fakeTimer {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.timers = slices.DeleteFunc(w.timers, func(t *fakeTimer) bool { return t.daemon != w.daemon })
	if len(w.timers) == 0 {
		return nil
	}
	first := slices.MinFunc(w.timers, func(a, b *fakeTimer) int {
		if c := a.at.Compare(b.at); c != 0 {
			return c
		}
		return a.seq - b.seq
	})
	if first.at.After(until) {
		return nil
	}
	w.timers = slices.DeleteFunc(w.timers, func(t *fakeTimer) bool { return t == first })
	if first.at.After(w.now) {
		w.now = first.at
	}
	return first
}

// fakeSystem is the system one daemon of a fakeWorld sees.
type fakeSystem struct {
	w      *fakeWorld
	daemon int
}

func (f *fakeSystem) startInTerminal(cmd *exec.Cmd, size *pty.Winsize) (*os.File, process, error) {
	w := f.w
	w.mu.Lock()
	over := w.over
	w.mu.Unlock()
	if over {
		return nil, nil, errors.New("the model run is over")
	}
	master, tty, err := pty.Open()
	if err != nil {
		return nil, nil, err
	}
	_ = pty.Setsize(master, size)
	w.mu.Lock()
	defer w.mu.Unlock()
	if p := w.liveLocked(cmd.Dir); p != nil {
		w.violate("a second process started in %s while pid %d still runs", cmd.Dir, p.pid)
	}
	if f.daemon != w.daemon {
		w.violate("daemon %d, which an upgrade in place replaced, started a process in %s", f.daemon, cmd.Dir)
	}
	if w.onSpawn != nil {
		if v := w.onSpawn(cmd.Dir); v != "" {
			w.violate("%s", v)
		}
	}
	w.lastPID++
	p := &fakeProc{
		pid: w.lastPID, dir: cmd.Dir, stamp: fmt.Sprintf("fake start %d", w.lastPID), tty: tty, leader: true,
		exited: make(chan struct{}), reapable: make(chan struct{}), owner: f.daemon, start: w.now,
	}
	w.procs[p.pid] = p
	w.launches[cmd.Dir]++
	if port := w.ports[cmd.Dir]; port > 0 && w.deaf[cmd.Dir] {
		delete(w.deaf, cmd.Dir)
	} else if port > 0 {
		w.listenLocked(p, port)
	}
	return master, &fakeHandle{w: w, p: p, daemon: f.daemon}, nil
}

func (f *fakeSystem) findProcess(pid int) (process, error) {
	f.w.mu.Lock()
	defer f.w.mu.Unlock()
	p := f.w.procs[pid]
	if p == nil {
		return nil, fmt.Errorf("no process %d", pid)
	}
	return &fakeHandle{w: f.w, p: p, daemon: f.daemon}, nil
}

// processStart: a zombie still has its entry, as in ps.
func (f *fakeSystem) processStart(pid int) string {
	f.w.mu.Lock()
	defer f.w.mu.Unlock()
	if p := f.w.procs[pid]; p != nil && !p.reaped {
		return p.stamp
	}
	return ""
}

func (f *fakeSystem) sameStart(pid int, saved string) bool {
	f.w.mu.Lock()
	hook := f.w.onSameStart
	f.w.mu.Unlock()
	if hook != nil {
		hook(pid)
	}
	return saved != "" && f.processStart(pid) == saved
}

func (f *fakeSystem) groupMembers(int) []time.Time { return nil }

// portInUse: a fake process listening on port, or a port a test marks
// busy; the other real ports of the machine are not the model's concern.
func (f *fakeSystem) portInUse(port int) bool {
	f.w.mu.Lock()
	defer f.w.mu.Unlock()
	for _, p := range f.w.procs {
		if p.ln != nil && p.port == port {
			return true
		}
	}
	return f.w.busy[port]
}

func (f *fakeSystem) signalGroup(pgid int, sig syscall.Signal) error {
	w := f.w
	w.mu.Lock()
	defer w.mu.Unlock()
	p := w.procs[pgid]
	if p == nil || (!p.leader && !p.orphan && p.reaped) {
		return syscall.ESRCH
	}
	if p.stuck {
		return nil
	}
	switch sig {
	case syscall.SIGINT:
		p.orphan = false
		if p.slow {
			p.interrupted = true
		} else {
			w.exitLocked(p, 128+int(sig), true)
		}
	case syscall.SIGTERM:
		if !p.slow {
			w.exitLocked(p, 128+int(sig), true)
		}
	case syscall.SIGKILL:
		p.orphan = false
		w.exitLocked(p, 128+int(sig), true)
	default:
		// Signal 0 only checks that the group lives; the supervisor sends
		// no other signal to a server's group.
	}
	w.closeIfGoneLocked(p)
	return nil
}

func (f *fakeSystem) afterFunc(d time.Duration, fn func()) {
	w := f.w
	w.mu.Lock()
	defer w.mu.Unlock()
	w.timerSeq++
	w.timers = append(w.timers, &fakeTimer{at: w.now.Add(d), seq: w.timerSeq, daemon: f.daemon, f: fn})
}

func (f *fakeSystem) after(d time.Duration) <-chan time.Time {
	ch := make(chan time.Time, 1)
	f.afterFunc(d, func() { ch <- f.w.clock() })
	return ch
}

// fakeHandle is one daemon's handle on a fake process.
type fakeHandle struct {
	w      *fakeWorld
	p      *fakeProc
	daemon int
}

func (h *fakeHandle) pid() int { return h.p.pid }

// exitWait returns once the leader exited, while this daemon still owns
// it; reap waits until the kernel lets it reap the zombie (reapable).
func (h *fakeHandle) exitWait() {
	h.w.mu.Lock()
	hook := h.w.onExitWait
	h.w.mu.Unlock()
	if hook != nil {
		hook(h.p.pid)
	}
	<-h.p.exited
	h.w.mu.Lock()
	mine := h.p.owner == h.daemon
	h.w.mu.Unlock()
	if !mine {
		select {} // this daemon was replaced in place: it no longer runs
	}
}

func (h *fakeHandle) reap() int {
	<-h.p.reapable
	h.w.mu.Lock()
	mine := h.p.owner == h.daemon
	if mine {
		h.p.reaped = true
	}
	code := h.p.code
	h.w.mu.Unlock()
	if !mine {
		select {}
	}
	return code
}

func (h *fakeHandle) zombie() (bool, error) {
	h.w.mu.Lock()
	look := h.w.onLookup
	h.w.mu.Unlock()
	if look != nil {
		look(h.p)
	}
	h.w.mu.Lock()
	defer h.w.mu.Unlock()
	select {
	case <-h.p.exited:
		// Once reaped, the pid may belong to another process that runs:
		// the strictest answer a kernel can give.
		return !h.p.reaped, nil
	default:
		return false, nil
	}
}

// handOver prepares s's handoff for an upgrade in place; false when s
// refused it. exec keeps the terminals open in the new image; here the
// next daemon gets its own descriptor for each. A terminal that cannot be
// kept (its run ended and closed it meanwhile) fails the upgrade and
// resumes s, as the daemon's re-exec does.
func handOver(s *Supervisor) ([]Handoff, bool) {
	hs, err := s.PrepareHandoff()
	if err != nil {
		return nil, false
	}
	for i := range hs {
		if _, err := KeepOnExec(hs[i].pty, true); err != nil {
			s.CancelHandoff()
			return nil, false
		}
		dup, err := dupFile(hs[i].pty)
		if err != nil {
			s.CancelHandoff()
			return nil, false
		}
		hs[i].PTY = dup
	}
	return hs, true
}

// dupFile duplicates f's descriptor while f cannot be closed, so a close
// meanwhile fails the call instead of duplicating a reused number.
func dupFile(f *os.File) (int, error) {
	rc, err := f.SyscallConn()
	if err != nil {
		return 0, err
	}
	dup, dupErr := -1, error(nil)
	if err := rc.Control(func(fd uintptr) { dup, dupErr = syscall.Dup(int(fd)) }); err != nil {
		return 0, err
	}
	return dup, dupErr
}

// newModelSupervisor is a supervisor of a model run: daemon of w, with
// cfg, the login environment already read, no desktop notifications and
// release as its port release.
func newModelSupervisor(w *fakeWorld, daemon int, cfg *config.Config, stateDir string, release func(int)) *Supervisor {
	s := newWithClock(cfg, stateDir, w.clock)
	s.sys = &fakeSystem{w: w, daemon: daemon}
	s.env.env, s.env.fetched = os.Environ(), time.Now()
	s.notifier = nil
	s.SetPortRelease(release)
	return s
}

// setPhase puts p in ph for a test that builds a state by hand, and puts
// it back down when the test ends, before the supervisor's own cleanup.
func setPhase(t *testing.T, p *proc, ph phase) {
	t.Helper()
	p.ph = ph
	t.Cleanup(func() { p.ph = idle{status: Stopped} })
}

// retireDaemon ends what a daemon of a model run leaves behind once the run
// is over, as its exit would: readiness loops (they see a newer
// generation), terminals and log files. Without it they add up over a long
// run and slow the tests after it.
func retireDaemon(s *Supervisor) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.procs {
		p.gen++
		if r := p.live(); r != nil {
			_ = r.pty.Close()
		}
		p.logs.Close()
	}
}

// fakeServers is a fake world for servers, which listen nowhere and are
// ready a moment after they start, with the config and the state
// directory the daemons of a test share. The daemons the test adds to
// daemons are retired at its end.
func fakeServers(t *testing.T, daemons *[]*Supervisor, servers ...config.Server) (*fakeWorld, *config.Config, string) {
	t.Helper()
	w := newFakeWorld()
	root := t.TempDir()
	for i := range servers {
		servers[i].Dir = filepath.Join(root, servers[i].Name)
		if err := os.Mkdir(servers[i].Dir, 0o700); err != nil {
			t.Fatal(err)
		}
		servers[i].Cmd, servers[i].Enabled, servers[i].ReadyAfter = "fake", true, 20*time.Millisecond
		servers[i].Restart = cmp.Or(servers[i].Restart, config.RestartNo)
	}
	t.Cleanup(func() {
		w.mu.Lock()
		w.over = true
		for _, p := range w.procs {
			p.orphan, p.stuck = false, false
			w.exitLocked(p, 137, true)
			w.reapableLocked(p)
			w.closeIfGoneLocked(p)
		}
		w.mu.Unlock()
		for _, s := range *daemons {
			retireDaemon(s)
		}
	})
	return w, &config.Config{Shell: "sh", Restore: true, Servers: servers}, filepath.Join(root, "state")
}

// fireDue runs the timers of w's current daemon due within d.
func fireDue(w *fakeWorld, s *Supervisor, d time.Duration) {
	until := w.clock().Add(d)
	for tm := w.nextTimer(until); tm != nil; tm = w.nextTimer(until) {
		go tm.f()
		quiet(s, 30*time.Millisecond)
	}
}

func launchesIn(w *fakeWorld, s *Supervisor, name string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.launches[s.procs[name].cfg.Dir]
}
