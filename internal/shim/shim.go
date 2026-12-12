// Package shim is the process that serves one run of one server (design
// section 3): it carries out the effects of the pure core
// (internal/shim/core) on the machine and feeds their results back. One
// goroutine, the group loop, owns the core state and is the only one that
// signals the group, takes its census and reaps the leader; the drain
// goroutine owns the terminal's output and the log, and the session
// goroutine (session.go) the control socket.
package shim

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"

	"github.com/padmk/portside/internal/procgroup"
	"github.com/padmk/portside/internal/shim/core"
	"github.com/padmk/portside/internal/shim/proto"
	"github.com/padmk/portside/internal/shim/seglog"
)

// Timings of design section 3.4.
const (
	recountEvery = 50 * time.Millisecond
	drainLimit   = 2 * time.Second
)

// Config is what a shim is started with.
type Config struct {
	Dir  string   // the run directory
	Lock *os.File // the run's lock, held through this descriptor
	Exe  string   // the executable started as shim-gate

	// trace, when set, is called before each effect is carried out.
	trace func(core.Effect)
}

// Main is the hidden shim command: shim <run dir>, with the run's lock as
// standard input and shim.log as standard output and error.
func Main(args []string) int {
	return runMain(args, nil)
}

func runMain(args []string, trace func(core.Effect)) int {
	runtime.GOMAXPROCS(1)
	debug.SetMemoryLimit(16 << 20)
	// Handlers, never Ignore: the server then starts with the default
	// dispositions even when the shim was started with these ignored. A
	// shim that receives one of them does nothing: the channel is never
	// read, and Notify drops what does not fit.
	signal.Notify(make(chan os.Signal, 1), unix.SIGHUP, unix.SIGINT, unix.SIGTERM)
	if len(args) != 1 {
		fmt.Fprintln(diag, "usage: shim <run directory>")
		return 2
	}
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(diag, err)
		return 2
	}
	return Run(Config{Dir: args[0], Lock: os.Stdin, Exe: exe, trace: trace})
}

// diag is shim.log, the shim's standard error, cut off after 64 KiB
// (design section 2.2).
var diag io.Writer = &capped{w: os.Stderr, left: 64 << 10}

type capped struct {
	mu   sync.Mutex
	w    io.Writer
	left int
}

func (c *capped) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := len(p)
	p = p[:min(n, c.left)]
	c.left -= len(p)
	if len(p) > 0 {
		if _, err := c.w.Write(p); err != nil {
			return 0, err
		}
	}
	return n, nil
}

// decode reads a waitid result: si_code CLD_EXITED (1 on Darwin and
// Linux) carries the exit status, the others the signal (then the code is
// 128 plus the signal).
func decode(code, status int32) core.Exit {
	const cldExited = 1
	if code == cldExited {
		return core.Exit{Code: int(status)}
	}
	return core.Exit{Code: 128 + int(status), Signal: int(status)}
}

// exitRecord is how end.json and status record an exit: the code when the
// leader exited, the signal's name when one ended it ("SIG" and its number
// for one without a name, such as Linux's real-time signals).
func exitRecord(e core.Exit) (code *int, signal string) {
	if e.Signal != 0 {
		if name := unix.SignalName(unix.Signal(e.Signal)); name != "" {
			return nil, name
		}
		return nil, "SIG" + strconv.Itoa(e.Signal)
	}
	return &e.Code, ""
}

type shell struct {
	cfg   Config
	st    core.State
	queue []core.Effect
	sess  *session

	spec   Spec
	cgroup string
	ln     *net.UnixListener
	master *os.File
	gateW  *os.File
	leader int             // the gate's pid, which is the leader's after the exec
	group  procgroup.Child // the leader's group, signalled until the leader is reaped

	log      *seglog.Writer
	final    chan struct{} // closed at s11: the drain's last read is under way
	drained  chan struct{} // closed when the drain goroutine has closed the log
	draining bool

	released time.Time
	ended    chan core.Exit
	exitAt   time.Time
	killErr  unix.Errno // the last kill's error

	recount <-chan time.Time
}

// Run runs the shim to its end and returns its exit code: 0 after the
// reap, 2 or 3 when it quit before the gate opened.
func Run(cfg Config) int {
	sh := &shell{cfg: cfg, sess: newSession(), ended: make(chan core.Exit, 1), final: make(chan struct{}), drained: make(chan struct{})}
	sh.feed(core.Boot{ID: filepath.Base(cfg.Dir)})
	for {
		for len(sh.queue) > 0 {
			eff := sh.queue[0]
			sh.queue = sh.queue[1:]
			if cfg.trace != nil {
				cfg.trace(eff)
			}
			if code, done := sh.do(eff); done {
				return code
			}
		}
		sh.wait()
	}
}

func (sh *shell) feed(ev core.Event) {
	var out []core.Effect
	sh.st, out = core.Step(sh.st, ev)
	sh.queue = append(sh.queue, out...)
}

// wait blocks until one event arrives with the queue empty and feeds it.
func (sh *shell) wait() {
	if sh.st.WantsRecount() && sh.recount == nil {
		sh.recount = time.After(recountEvery)
	}
	var accepted <-chan uint64
	var frames <-chan core.Frame
	if sh.st.Accepting() {
		accepted = sh.sess.accepted
	}
	if sh.st.Reading() {
		frames = sh.sess.frames
	}
	var drained <-chan struct{}
	if sh.draining {
		drained = sh.drained
	}
	select {
	case e := <-sh.ended:
		sh.exitAt = time.Now()
		sh.feed(core.LeaderEnded{Exit: e})
	case <-sh.recount:
		sh.recount = nil
		sh.feed(core.Recount{})
	case <-drained:
		sh.draining = false
		sh.feed(core.Drained{})
	case c := <-accepted:
		sh.feed(core.Accepted{Conn: c})
	case f := <-frames:
		sh.feed(f)
	case c := <-sh.sess.closed:
		sh.feed(core.Closed{Conn: c})
	}
}

// mark is w's output cursor.
func mark(w *seglog.Writer) proto.LogMark {
	pos := w.Pos()
	return proto.LogMark{Gen: pos.Gen, Off: pos.Off, Lost: w.Lost()}
}

var results = map[core.Result]string{core.Delivered: proto.Delivered, core.Empty: proto.Empty, core.Refused: proto.Refused, core.Failed: proto.Failed}

// status is the core's status as sent, but the cursor, which the session
// adds as it writes.
func (sh *shell) status(st core.Status) proto.StatusMsg {
	m := proto.StatusMsg{
		Proto: st.Proto, ID: st.ID, Phase: st.Phase.String(), PGID: st.PGID,
		Members: st.Members, LastSig: st.LastSig, LastKind: sigName[st.LastKind],
	}
	if st.HasExit {
		code, signal := exitRecord(st.Exit)
		m.Exit = &proto.Exit{Code: code, Signal: signal, At: sh.exitAt}
	}
	return m
}

// reply hands a frame the core decided to the session.
func (sh *shell) reply(eff core.Effect) {
	switch e := eff.(type) {
	case core.SendStatus:
		sh.sess.sendStatus(e.Conn, sh.status(e.Status))
	case core.SendAck:
		ack := proto.AckMsg{N: e.N, Result: results[e.Result]}
		if e.Result == core.Failed {
			ack.Errno = int(sh.killErr)
		}
		sh.sess.send(e.Conn, proto.JSON(proto.Ack, ack), false)
	case core.SendError:
		sh.sess.send(e.Conn, proto.JSON(proto.Error, proto.ErrorMsg{Code: proto.Version, Err: fmt.Sprintf("this shim's protocol level is %d", core.Proto)}), false)
	case core.CloseConn:
		sh.sess.send(e.Conn, nil, true)
	}
}

// do carries out one effect; done reports that the shim ends with code.
func (sh *shell) do(eff core.Effect) (code int, done bool) {
	switch e := eff.(type) {
	case core.CheckLock:
		sh.feed(core.LockChecked{OK: sh.reason(checkLock(sh.cfg.Lock, sh.cfg.Dir))})
	case core.ReadSpec:
		sh.feed(sh.readSpec())
	case core.Listen:
		sh.feed(core.Listening{OK: sh.reason(sh.listen())})
	case core.StartGate:
		err := sh.startGate()
		sh.feed(core.GateStarted{OK: sh.reason(err), PGID: sh.leader})
	case core.WriteBanner:
		pos, err := sh.openLog()
		sh.feed(core.BannerWritten{OK: sh.reason(err), Pos: core.LogPos{Gen: int(pos.Gen), Off: int(pos.Off)}})
	case core.WriteChild:
		sh.feed(core.ChildWritten{OK: sh.reason(sh.writeChild(e))})
	case core.ReleaseGate:
		sh.release()
		go sh.sess.serve(sh.ln, sh.master) // s8
		sh.feed(core.GateReleased{})
	case core.SendStatus, core.SendAck, core.SendError, core.CloseConn:
		sh.reply(eff)
	case core.Kill:
		sh.feed(core.Killed{Conn: e.Conn, N: e.N, Sig: e.Sig, Errno: sh.kill(e)})
	case core.Count:
		n, err := members(sh.leader, sh.cgroup)
		if err != nil {
			n = -1
		}
		sh.feed(core.Counted{Members: n})
	case core.KillScope:
		killScope(sh.cgroup)
	case core.Drain:
		sh.draining = true
		close(sh.final)
		_ = sh.master.SetReadDeadline(time.Now().Add(drainLimit)) // pollable: see pollable
	case core.WriteEnd:
		sh.writeEnd(e)
	case core.Retire:
		return sh.retire(), true
	case core.Quit:
		if sh.gateW != nil {
			_ = sh.gateW.Close() // the gate sees end of file and exits 125
		}
		return e.Code, true
	}
	return 0, false
}

// reason writes a failed step's reason to shim.log and reports success.
func (sh *shell) reason(err error) bool {
	if err != nil {
		fmt.Fprintln(diag, "shim:", err)
	}
	return err == nil
}

func (sh *shell) readSpec() core.SpecRead {
	spec, code, err := readSpec(sh.cfg.Dir)
	if err == nil {
		sh.cgroup, err = placement(spec)
	}
	if err != nil {
		sh.reason(err)
		if code == core.SpecOK {
			code = core.SpecOther
		}
	}
	sh.spec = spec
	return core.SpecRead{Err: code, Scope: sh.cgroup != ""}
}

// listen binds the socket (s3). It does not accept: the session goroutine
// does, once the gate is open.
func (sh *shell) listen() error {
	var lc net.ListenConfig
	sock := filepath.Join(sh.cfg.Dir, SockFile)
	l, err := lc.Listen(context.Background(), "unix", sock)
	if err != nil {
		return err
	}
	sh.ln = l.(*net.UnixListener)
	sh.ln.SetUnlinkOnClose(false) // the shim removes nothing
	return os.Chmod(sock, 0o600)
}

// startGate opens the terminal and starts shim-gate as the leader of a new
// session on it, with the gate pipe's read end as descriptor 3 (s4). The
// child gets the terminal and the pipe only.
func (sh *shell) startGate() error {
	master, tty, err := pty.Open()
	if err != nil {
		return err
	}
	defer tty.Close() // the child holds its own copy
	if sh.spec.Cols > 0 && sh.spec.Rows > 0 {
		_ = unix.IoctlSetWinsize(int(tty.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Col: sh.spec.Cols, Row: sh.spec.Rows}) // the default size serves too
	}
	sh.master = pollable(master)
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	defer r.Close()
	p, err := os.StartProcess(sh.cfg.Exe, append([]string{sh.cfg.Exe, "shim-gate"}, sh.spec.Argv...), &os.ProcAttr{
		Dir:   sh.spec.Dir,
		Env:   sh.spec.Env,
		Files: []*os.File{tty, tty, tty, r},
		Sys:   &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0},
	})
	if err != nil {
		_ = w.Close()
		return err
	}
	sh.gateW, sh.leader, sh.group = w, p.Pid, procgroup.Of(p)
	return nil
}

// pollable returns f as a non-blocking file that Go's poller serves, so a
// read deadline ends a read under way, and closes f. It returns f itself
// when that fails.
func pollable(f *os.File) *os.File {
	rc, err := f.SyscallConn()
	if err != nil {
		return f
	}
	dup := -1
	_ = rc.Control(func(fd uintptr) { dup, _ = unix.FcntlInt(fd, unix.F_DUPFD_CLOEXEC, 0) })
	if dup < 0 {
		return f
	}
	if err := unix.SetNonblock(dup, true); err != nil {
		_ = unix.Close(dup)
		return f
	}
	g := os.NewFile(uintptr(dup), f.Name())
	_ = f.Close()
	return g
}

// openLog opens the log, writes the banner and starts the drain (s5). The
// position after the banner is logStart.
func (sh *shell) openLog() (seglog.Pos, error) {
	w, err := seglog.Open(sh.spec.LogDir, sh.spec.Server, sh.spec.LogLimit)
	if err != nil {
		return seglog.Pos{}, err
	}
	if sh.spec.Banner != "" {
		w.Write([]byte(sh.spec.Banner))
	}
	sh.log = w
	sh.sess.cursor(mark(w))
	go drain(sh.master, w, sh.sess, sh.final, sh.drained)
	return w.Pos(), nil
}

// drain copies the terminal into the log, publishing the cursor after
// each write, until the terminal ends or the read deadline set at s11
// passes, then closes the log and publishes the final cursor. Before s11
// (final), EIO only means that no process has the terminal open now; one
// may open it again, so the drain reads on.
func drain(master io.Reader, w *seglog.Writer, sess *session, final <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	buf := make([]byte, 32<<10)
	wait := time.Millisecond
	for {
		n, err := master.Read(buf)
		if n > 0 {
			w.Write(buf[:n])
			sess.cursor(mark(w))
			wait = time.Millisecond
		}
		if errors.Is(err, unix.EIO) {
			select {
			case <-final:
			case <-time.After(wait):
				wait = min(2*wait, 100*time.Millisecond)
				continue
			}
		}
		if err != nil {
			break
		}
	}
	_ = w.Close() // every byte went through Write; a loss is counted and marked
	sess.cursor(mark(w))
}

func (sh *shell) writeChild(e core.WriteChild) error {
	start, err := procStart(sh.leader)
	if err != nil {
		return fmt.Errorf("the leader's start: %w", err)
	}
	self, err := procStart(os.Getpid())
	if err != nil {
		return fmt.Errorf("the shim's start: %w", err)
	}
	return writeOnce(sh.cfg.Dir, ChildFile, Child{
		PID: sh.leader, Start: start, PGID: e.PGID, At: time.Now(),
		Shim:     Proc{PID: os.Getpid(), Start: self},
		LogStart: seglog.Pos{Gen: int64(e.LogStart.Gen), Off: int64(e.LogStart.Off)},
		Cgroup:   sh.cgroup,
	})
}

// release writes the gate byte (s7) and starts watching the leader. A gate
// that died meanwhile fails the write; the watch then reports its end.
func (sh *shell) release() {
	_, _ = sh.gateW.Write([]byte{1})
	_ = sh.gateW.Close() // only the shim ever held the write end
	sh.gateW = nil
	sh.released = time.Now()
	go func(pid int) {
		e, err := waitLeader(pid)
		if err != nil {
			e = core.Exit{Code: -1} // cannot happen for an unreaped child: the code is unknown
		}
		sh.ended <- e
	}(sh.leader)
}

var sigNum = map[core.Sig]unix.Signal{core.SigInt: unix.SIGINT, core.SigTerm: unix.SIGTERM, core.SigKill: unix.SIGKILL}

// kill signals the group of the leader this shim started; the core's
// e.PGID is that group, from the shim's own report of the gate.
func (sh *shell) kill(e core.Kill) core.Errno {
	err := procgroup.Signal(sh.group, sigNum[e.Sig])
	// Darwin answers EPERM, not ESRCH, for a group of only the unreaped
	// leader; the census tells that case.
	if errors.Is(err, unix.EPERM) {
		if n, cerr := members(sh.group.ID(), sh.cgroup); cerr == nil && n == 0 {
			err = unix.ESRCH
		}
	}
	switch {
	case err == nil:
		return core.OK
	case errors.Is(err, unix.ESRCH):
		return core.ESRCH
	}
	sh.killErr = 0
	_ = errors.As(err, &sh.killErr) // kill fails with an errno only
	return core.EOther
}

// writeEnd writes end.json once (s12).
func (sh *shell) writeEnd(e core.WriteEnd) {
	end := End{At: sh.exitAt, UptimeMs: sh.exitAt.Sub(sh.released).Milliseconds(), LogEnd: sh.log.Pos(), Lost: sh.log.Lost(), Stopped: e.Stopped}
	end.Code, end.Signal = exitRecord(e.Exit)
	sh.feed(core.EndWritten{OK: sh.reason(writeOnce(sh.cfg.Dir, EndFile, end))})
}

// retire is s13: close the socket, the session and the terminal, reap the
// leader.
func (sh *shell) retire() int {
	_ = sh.ln.Close() // no session after F3
	close(sh.sess.done)
	_ = sh.master.Close() // drained
	for {
		var ws unix.WaitStatus
		if _, err := unix.Wait4(sh.leader, &ws, 0, nil); !errors.Is(err, unix.EINTR) {
			return 0
		}
	}
}
