package explore

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"sync"

	"github.com/padmk/portside/internal/shim/core"
	rv "github.com/padmk/portside/internal/supervisor/runview"
)

// The fake kernel of section 11.1: processes, locks, files, sockets and
// the boot id, with the parent-death facts. Everything is a slice of
// values, so a copy of the slices is a copy of the world and the %v
// encoding is canonical.

type procKind uint8

const (
	pDaemon procKind = iota + 1
	pShim
	pLeader
	pMember
)

type proc struct {
	Pid, Pgid, Sid int
	Start          int // start stamp; 0 for daemons
	Kind           procKind
	Run            string
	Zombie         bool
	Code           int
	// Handles is a process that handles SIGHUP, SIGINT and SIGTERM and
	// keeps running; only SIGKILL ends it.
	Handles  bool
	Left     bool
	Released bool // a leader past the gate: user code runs
	Scope    bool // in its run's scope cgroup
	Printed  bool // its output reached the PTY
	// Hup is a SIGHUP on its way from a closed PTY.
	Hup bool
}

type where uint8

const (
	staging where = iota + 1
	visible
)

type dir struct {
	ID    string
	Where where
	// Unsynced is a publication whose directory sync failed: a reboot
	// undoes it. SettledUnsynced is the same for F4.
	Unsynced, SettledUnsynced bool
	Server                    string
	Port                      int
	Boot                      int
	Scope                     bool
	SpecBad                   bool
	Lock                      []int // pids holding the lock's open description
	Listening                 bool
	// The facts F1 to F4.
	Child                 bool
	ChildPGID, ChildStart int
	LogStart              int
	Ready, End, Settled   bool
	EndCode               int
	EndStopped            bool
	// Killed is the signal ledger's record that a signal to the run
	// executed (delivered or empty): what a stopped lost run needs.
	Killed bool
	// SettledBy is the daemon whose CreateSettled made F4, while it lives:
	// the settlement receipt "found" is due only to it.
	SettledBy int
}

type frame struct {
	Ack    bool
	Error  bool
	N      uint64
	Result core.Result
	Status core.Status
}

// conn is a unix stream connection; Conns keeps connect order, which is
// accept order (assumption A12).
type conn struct {
	ID                       uint64
	Run                      string
	Daemon                   int
	Accepted                 bool
	ToShim                   []core.Msg
	ToDaemon                 []frame
	DaemonClosed, ShimClosed bool
	// Stalled is a frame to the shim cut short: the shim waits for its
	// rest until the daemon closes.
	Stalled bool
	// Reset drops what is in flight; each open side reads its end next.
	Reset bool
	// Torn: the shim's last frame to the daemon was cut short and the
	// shim's side gave up on the connection (its write deadline): the
	// daemon reads the frames before it, then end of file.
	Torn bool
	// The signal ledger's frames: HelloRead, the shim read a hello on it;
	// Proved, the first frame the daemon read on it was a status of its
	// run and level, and no later one was invalid; Read, the daemon read
	// a status or error on it; Last, the last status the daemon read.
	HelloRead, Proved, Read bool
	Last                    core.Status
}

type shimActor struct {
	Pid     int
	Run     string
	Core    core.State
	Queue   []core.Effect
	Stopped bool // SIGSTOP
	Buf     int  // output in the PTY not yet in the log
	// Result is the result of a durable write (F1, F3) that took effect
	// and has not reached the core yet.
	Result core.Event
}

// pending is an effect carried out whose result the daemon has not
// received yet: its lane waits.
type pending struct {
	Lane string
	Ev   rv.Event
}

// daemonActor is a daemon process, or with Printer the stop-all CLI; Boot
// is where its start stands.
type daemonActor struct {
	Pid     int
	Printer bool
	Boot    boot
	Mode    marker // the first shutdown request delivered to this process
	Core    rv.Daemon
	Queue   []rv.Effect
	Pending []pending
	Life    lifeFake
}

// boot is a step of a daemon process's start (world.boot).
type boot uint8

const (
	bootLock boot = iota
	bootSweep
	bootMarker
	bootInventory
	bootUp
)

// marker is the stop marker (fact G3).
type marker uint8

const (
	markerNone marker = iota
	markerDetach
	markerAll
)

// lifeFake plays the daemon's lifecycle core: what it learned from the
// run view's reports and what it has sent. The adversary sends any
// message of the contract this allows, including a fork result;
// the fair core restores at the inventory, applies every exit it is
// offered, escalates in a stop-all and finishes a detach.
type lifeFake struct{ Runs []coreRun }

// launchStep is the fake worker's next action. Both publishing the
// directory and forking a shim can precede their result by a crash.
type launchStep uint8

const (
	noLaunch launchStep = iota
	doStage
	doPublish
	answerPublish
	doFork
	answerFork
	answerFailedFork
)

type coreRun struct {
	ID, Server string
	Port       int
	Launch     launchStep
	// Spawning: a start awaits its result. Ended: an exit awaits
	// ExitApplied.
	Spawning, Held, Ended bool
	// Asked is the signal of the Signal awaiting Signalled, the request
	// half of the signal ledger; Kind the highest signal sent or seen
	// executed.
	Asked, Kind core.Sig
}

func (l *lifeFake) run(id string) *coreRun {
	for i := range l.Runs {
		if l.Runs[i].ID == id {
			return &l.Runs[i]
		}
	}
	return nil
}

// server is a configured server.
type server struct {
	Name string
	Port int
}

// logEntry is one record of a server's log.
type logEntry struct {
	Run  string // the writer's run, empty for the daemon
	Kind logKind
}

type logKind uint8

const (
	logBanner logKind = iota + 1
	logOutput
	logDaemon
)

type serverLog struct {
	Server  string
	Entries []logEntry
}

// budget is what the adversary may still spend on one path.
type budget struct{ Req, Kernel, Fault, Crash int }

type world struct {
	Boot       int
	Procs      []proc
	Stamp      int
	DaemonLock int
	Dirs       []dir
	Marker     marker
	Config     []server
	Conns      []conn
	Logs       []serverLog
	NextRun    int
	Shims      []shimActor
	Daemons    []daemonActor
	Left       budget
	Reloaded   bool
	// ReadErr holds one-shot read errors, "run:what" with what one of
	// lock, boot, census, count.
	ReadErr []string
	// ForkOnKill is a run whose next scope sweep races a fork.
	ForkOnKill string
	// AskDetach is a detach the daemon has not received yet; the CLI
	// retries until it does. A stop-all CLI (the printer) retries until it
	// prints, so every daemon holding the lock meanwhile receives it.
	AskDetach bool
	// AwaitAnswer: a stop-all CLI was started and has neither printed its
	// verdict nor been killed (P3).
	AwaitAnswer bool
	// Ghosts: what the invariants need about the past, from what the
	// adversary did and saw.
	AllPids []int    // daemons in a stop-all: asked, or the CLI
	Applied []string // runs whose exit a core applied (durable, by key)
	// Undone: runs whose F4 a reboot undid after its sync failed. Until
	// they are settled again they may share a name with a newer run, and
	// their effects may fire once more (2.2).
	Undone []string
	// Kills is the signal ledger's syscalls: each executed signal number
	// with its result.
	Kills     []killRec
	Crashed   []string
	Recovered []string
	viol      []string
}

// killRec is an executed kill: request N of Run, delivered or empty.
type killRec struct {
	Run string
	N   uint64
	Res core.Result
}

func (w *world) clone() *world {
	c := *w
	c.Procs = slices.Clone(w.Procs)
	c.Dirs = slices.Clone(w.Dirs)
	for i := range c.Dirs {
		c.Dirs[i].Lock = slices.Clone(c.Dirs[i].Lock)
	}
	c.Config = slices.Clone(w.Config)
	c.Conns = slices.Clone(w.Conns)
	for i := range c.Conns {
		c.Conns[i].ToShim, c.Conns[i].ToDaemon = slices.Clone(c.Conns[i].ToShim), slices.Clone(c.Conns[i].ToDaemon)
	}
	c.Logs = slices.Clone(w.Logs)
	for i := range c.Logs {
		c.Logs[i].Entries = slices.Clone(c.Logs[i].Entries)
	}
	c.Shims = slices.Clone(w.Shims)
	for i := range c.Shims {
		c.Shims[i].Queue = slices.Clone(c.Shims[i].Queue)
	}
	c.Daemons = slices.Clone(w.Daemons)
	for i := range c.Daemons {
		c.Daemons[i].Core = c.Daemons[i].Core.Clone()
		c.Daemons[i].Queue = slices.Clone(c.Daemons[i].Queue)
		c.Daemons[i].Pending = slices.Clone(c.Daemons[i].Pending)
		c.Daemons[i].Life.Runs = slices.Clone(c.Daemons[i].Life.Runs)
	}
	c.ReadErr, c.Applied, c.Undone = slices.Clone(w.ReadErr), slices.Clone(w.Applied), slices.Clone(w.Undone)
	c.AllPids = slices.Clone(w.AllPids)
	c.Kills, c.Crashed, c.Recovered = slices.Clone(w.Kills), slices.Clone(w.Crashed), slices.Clone(w.Recovered)
	c.viol = nil
	return &c
}

type stateKey [16]byte

// key is a hash of the world's canonical encoding: a walk of its values
// with interface values tagged by type, start stamps renumbered in order
// of appearance, and each run's wait numbers counted back from its
// current one (stamps and wait numbers are compared only for equality, so
// the counters themselves carry no behavior).
func (w *world) key() stateKey {
	c := *w
	c.Procs, c.Dirs, c.Daemons = slices.Clone(w.Procs), slices.Clone(w.Dirs), slices.Clone(w.Daemons)
	for i := range c.Daemons {
		d := &c.Daemons[i]
		d.Core = d.Core.Clone()
		cur := map[string]uint32{}
		for j := range d.Core.Runs {
			cur[d.Core.Runs[j].ID] = d.Core.Runs[j].Op
			d.Core.Runs[j].Op = 0
		}
		d.Queue, d.Pending = slices.Clone(d.Queue), slices.Clone(d.Pending)
		for j := range d.Queue {
			d.Queue[j] = rebase(d.Queue[j], cur)
		}
		for j := range d.Pending {
			d.Pending[j].Ev = rebase(d.Pending[j].Ev, cur)
		}
	}
	stamps := map[int]int{}
	renum := func(v int) int {
		if v == 0 {
			return 0
		}
		if n, ok := stamps[v]; ok {
			return n
		}
		stamps[v] = len(stamps) + 1
		return len(stamps)
	}
	for i := range c.Dirs {
		c.Dirs[i].ChildStart = renum(c.Dirs[i].ChildStart)
	}
	for i := range c.Procs {
		c.Procs[i].Start = renum(c.Procs[i].Start)
	}
	c.Stamp = 0
	h := sha256.Sum256(encode(nil, reflect.ValueOf(c)))
	var k stateKey
	copy(k[:], h[:])
	return k
}

// rebase returns x with the wait number its rv.Try carries, if any,
// counted back from its run's current one in cur.
func rebase[T any](x T, cur map[string]uint32) T {
	v := reflect.ValueOf(x)
	if v.Kind() != reflect.Struct || !v.FieldByName("Try").IsValid() {
		return x
	}
	c := reflect.New(v.Type()).Elem()
	c.Set(v)
	t := c.FieldByName("Try").Addr().Interface().(*rv.Try)
	t.Op = cur[t.Run] - t.Op
	return c.Interface().(T)
}

var typeIDs sync.Map // reflect.Type to its tag

func encode(b []byte, v reflect.Value) []byte {
	switch v.Kind() {
	case reflect.Struct:
		for i := range v.NumField() {
			b = encode(b, v.Field(i))
		}
	case reflect.Slice:
		b = binary.AppendUvarint(b, uint64(v.Len()))
		for i := range v.Len() {
			b = encode(b, v.Index(i))
		}
	case reflect.Interface:
		if v.IsNil() {
			return append(b, 0)
		}
		e := v.Elem()
		id, _ := typeIDs.LoadOrStore(e.Type(), e.Type().String())
		b = binary.AppendUvarint(b, uint64(len(id.(string))))
		b = append(b, id.(string)...)
		b = encode(b, e)
	case reflect.String:
		b = binary.AppendUvarint(b, uint64(v.Len()))
		b = append(b, v.String()...)
	case reflect.Bool:
		if v.Bool() {
			return append(b, 1)
		}
		return append(b, 0)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		b = binary.AppendVarint(b, v.Int())
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		b = binary.AppendUvarint(b, v.Uint())
	default:
		panic("encode: unsupported kind " + v.Kind().String())
	}
	return b
}

func (w *world) fail(format string, args ...any) {
	w.viol = append(w.viol, fmt.Sprintf(format, args...))
}

func (w *world) proc(pid int) *proc {
	for i := range w.Procs {
		if w.Procs[i].Pid == pid {
			return &w.Procs[i]
		}
	}
	return nil
}

func (w *world) dir(id string) *dir {
	for i := range w.Dirs {
		if w.Dirs[i].ID == id {
			return &w.Dirs[i]
		}
	}
	return nil
}

func (w *world) conn(id uint64) *conn {
	for i := range w.Conns {
		if w.Conns[i].ID == id {
			return &w.Conns[i]
		}
	}
	return nil
}

func (w *world) shimOf(run string) *shimActor {
	for i := range w.Shims {
		if w.Shims[i].Run == run {
			return &w.Shims[i]
		}
	}
	return nil
}

func (w *world) leaderOf(run string) *proc {
	for i := range w.Procs {
		if w.Procs[i].Kind == pLeader && w.Procs[i].Run == run {
			return &w.Procs[i]
		}
	}
	return nil
}

func (w *world) log(server string) *serverLog {
	for i := range w.Logs {
		if w.Logs[i].Server == server {
			return &w.Logs[i]
		}
	}
	w.Logs = append(w.Logs, serverLog{Server: server})
	return &w.Logs[len(w.Logs)-1]
}

// newPid is the lowest id not in use as a process, group or session id:
// the kernel never reuses an id while it is in use (section 11.1).
func (w *world) newPid() int {
	for pid := 2; ; pid++ {
		used := false
		for _, p := range w.Procs {
			if p.Pid == pid || p.Pgid == pid || p.Sid == pid {
				used = true
				break
			}
		}
		if !used {
			return pid
		}
	}
}

func (w *world) newConnID() uint64 {
	for id := uint64(1); ; id++ {
		if w.conn(id) == nil && !w.connReferenced(id) {
			return id
		}
	}
}

func (w *world) connReferenced(id uint64) bool {
	for _, s := range w.Shims {
		if s.Core.Conn == id {
			return true
		}
	}
	for _, d := range w.Daemons {
		for _, r := range d.Core.Runs {
			if r.Conn() == id {
				return true
			}
		}
	}
	return false
}

func (w *world) spawn(p proc) *proc {
	p.Pid = w.newPid()
	if p.Kind != pDaemon {
		w.Stamp++
		p.Start = w.Stamp
	}
	if p.Pgid == 0 {
		p.Pgid, p.Sid = p.Pid, p.Pid
	}
	w.Procs = append(w.Procs, p)
	return &w.Procs[len(w.Procs)-1]
}

// exit ends a process with the kernel's consequences.
func (w *world) exit(pid, code int) {
	p := w.proc(pid)
	if p == nil || p.Zombie {
		return
	}
	switch p.Kind {
	case pDaemon:
		w.removeProc(pid)
		w.Daemons = slices.DeleteFunc(w.Daemons, func(d daemonActor) bool { return d.Pid == pid })
		for i := range w.Conns {
			if w.Conns[i].Daemon == pid {
				w.Conns[i].DaemonClosed = true
			}
		}
		w.dropHolder(pid)
		if w.DaemonLock == pid {
			w.DaemonLock = 0
		}
	case pShim:
		run := p.Run
		w.removeProc(pid)
		w.Shims = slices.DeleteFunc(w.Shims, func(s shimActor) bool { return s.Pid == pid })
		w.dropHolder(pid)
		if d := w.dir(run); d != nil {
			d.Listening = false
		}
		for i := range w.Conns {
			if w.Conns[i].Run == run {
				w.Conns[i].ShimClosed = true
			}
		}
		w.ptyClosed(run)
	case pLeader:
		if w.shimOf(p.Run) != nil {
			p.Zombie, p.Code = true, code
			return
		}
		w.removeProc(pid)
	case pMember:
		w.removeProc(pid)
	}
}

// ptyClosed is the end of a shim: init reaps its zombie leader, a leader
// still behind the gate sees end of file and exits 125, and a SIGHUP is
// on its way to the rest of the session (aHangup delivers it). The
// product does not depend on who dies of it: any process may survive,
// and one that handles SIGHUP always does.
func (w *world) ptyClosed(run string) {
	l := w.leaderOf(run)
	if l == nil {
		return
	}
	sid := l.Sid
	if l.Zombie || !l.Released {
		w.removeProc(l.Pid)
	}
	for i := range w.Procs {
		if p := &w.Procs[i]; p.Sid == sid && !p.Zombie && (p.Kind == pLeader || p.Kind == pMember) {
			p.Hup = true
		}
	}
}

// hangup delivers the SIGHUP: each process that does not handle it ends;
// the others survive, reparented.
func (w *world) hangup() {
	w.Procs = slices.DeleteFunc(w.Procs, func(p proc) bool { return p.Hup && !p.Handles })
	for i := range w.Procs {
		w.Procs[i].Hup = false
	}
}

func (w *world) removeProc(pid int) {
	w.Procs = slices.DeleteFunc(w.Procs, func(p proc) bool { return p.Pid == pid })
}

func (w *world) dropHolder(pid int) {
	for i := range w.Dirs {
		w.Dirs[i].Lock = slices.DeleteFunc(w.Dirs[i].Lock, func(h int) bool { return h == pid })
	}
}

// members is what the live shim's membership check sees (section 3.6).
func (w *world) members(run string, pgid int, scope bool) int {
	n := 0
	for _, p := range w.Procs {
		if p.Zombie || p.Kind == pShim || p.Kind == pDaemon {
			continue
		}
		if scope && p.Scope && p.Run == run || !scope && p.Pgid == pgid {
			n++
		}
	}
	return n
}

// groupObs is what classify's membership check reads for a dead shim.
func (w *world) groupObs(d *dir) rv.GroupObs {
	o := rv.GroupObs{Scope: d.Scope, Census: 0}
	if d.Scope {
		// An unread cgroup.events says nothing about the scope: it may be
		// populated or empty, and it is not gone.
		if w.readErr(d.ID, "census") {
			o.Unread = true
			return o
		}
		o.Populated = w.members(d.ID, 0, true) > 0
		o.CgroupGone = !o.Populated
		return o
	}
	if p := w.proc(d.ChildPGID); p != nil && !p.Zombie {
		o.Leader = rv.ProcObs{Present: true, Start: strconv.Itoa(p.Start)}
	}
	o.Census = w.members(d.ID, d.ChildPGID, false)
	if w.readErr(d.ID, "census") {
		o.Census = -1
	}
	return o
}

// alive reports the live processes of a run that the guarantees cover:
// the shim, and the members (in plain mode only those in its group).
func (w *world) alive(run string) bool {
	for _, p := range w.Procs {
		if p.Run != run || p.Zombie || p.Kind == pDaemon {
			continue
		}
		if p.Kind == pShim || p.Scope || !p.Left {
			return true
		}
	}
	return false
}

// prune drops history no check can use any more, so that states that
// differ only in it are one state: kill records of a run whose shim is
// gone and to which no daemon has a signal out (I10, Signalled), records
// of a run nothing knows any more, the marks of daemons that have exited
// (also as the creator of settled), and the log of a server with no run
// directory (I17 reads from a run's own logStart on).
func (w *world) prune() {
	known := func(run string) bool {
		if w.dir(run) != nil {
			return true
		}
		for _, d := range w.Daemons {
			if d.Core.Run(run) != nil {
				return true
			}
		}
		return false
	}
	w.Kills = slices.DeleteFunc(w.Kills, func(k killRec) bool { return w.shimOf(k.Run) == nil && !w.signalOut(k.Run) })
	w.Crashed = slices.DeleteFunc(w.Crashed, func(r string) bool { return !known(r) })
	w.Recovered = slices.DeleteFunc(w.Recovered, func(r string) bool { return !known(r) })
	w.Applied = slices.DeleteFunc(w.Applied, func(r string) bool { return !known(r) })
	w.Undone = slices.DeleteFunc(w.Undone, func(r string) bool { return !known(r) })
	gone := func(pid int) bool { return w.daemon(pid) == nil }
	w.AllPids = slices.DeleteFunc(w.AllPids, gone)
	for i := range w.Dirs {
		if gone(w.Dirs[i].SettledBy) {
			w.Dirs[i].SettledBy = 0
		}
	}
	w.Logs = slices.DeleteFunc(w.Logs, func(l serverLog) bool {
		return !slices.ContainsFunc(w.Dirs, func(d dir) bool { return d.Server == l.Server })
	})
}

// signalOut is whether a daemon has a signal to run out, whose Signalled
// the ledger checks.
func (w *world) signalOut(run string) bool {
	for _, d := range w.Daemons {
		if r := d.Core.Run(run); r != nil && r.Sig.Sig != 0 {
			return true
		}
	}
	return false
}

// gc drops connections both ends are done with, and those the daemon
// closed before the shim accepted them: such a connection holds only a
// hello (signals go only on a proven session), so accepting it later
// would only answer a closed peer.
func (w *world) gc() {
	w.Conns = slices.DeleteFunc(w.Conns, func(c conn) bool {
		if c.DaemonClosed && !c.Accepted && !slices.ContainsFunc(c.ToShim, func(m core.Msg) bool { return m.Kind != core.MsgHello }) {
			return true
		}
		return c.DaemonClosed && c.ShimClosed && !w.connReferenced(c.ID)
	})
}

func (w *world) daemon(pid int) *daemonActor {
	for i := range w.Daemons {
		if w.Daemons[i].Pid == pid {
			return &w.Daemons[i]
		}
	}
	return nil
}

// serving is the daemon that answers requests, if any.
func (w *world) serving() *daemonActor {
	for i := range w.Daemons {
		if d := &w.Daemons[i]; d.Boot == bootUp && d.Mode == markerNone {
			return d
		}
	}
	return nil
}
