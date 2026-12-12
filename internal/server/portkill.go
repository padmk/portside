package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/padmk/portside/internal/ports"
	"github.com/padmk/portside/internal/supervisor"
)

// The kill action frees a port another process holds: POST
// /api/listeners/kill with the listener a client saw (port, pid and the
// process's start time). It is the only route by which the daemon signals a
// process it did not start; Start and Restart never do.
//
// Right before it signals, the action checks again that the same process
// still listens on the port. A plain request sends SIGTERM and waits up to
// killGrace for the port to be free; one with force sends SIGKILL. It never
// escalates on its own: a port still busy is reported with its holder, and
// the client may ask again with force. A holder that is a server this
// daemon runs gets an ordinary Stop instead of a signal.
//
// With thenStart the action starts that server once the port is free. The
// actions under way are tracked by port, here and never in the saved
// state. Every route that stops or removes a server goes through
// cancelKills (the stop routes, a bulk or group Stop for all its members, a
// config apply for the servers it drops), and the shutdown route and the
// daemon's end through EndKills: they cancel the actions on that server's
// port, those that would start it and those stopping it as their holder.
// Each signal, Stop and start an action makes is decided under the same
// lock, so a cancellation accepted first prevents it.

// killGrace is how long a kill action waits for the port to be free.
const killGrace = 5 * time.Second

// KillRequest is a kill action's request.
type KillRequest struct {
	Port int `json:"port"`
	PID  int `json:"pid"`
	// Start is the process's start time as the client saw it
	// (ports.Listener.Start).
	Start string `json:"start"`
	// Force sends SIGKILL instead of SIGTERM.
	Force bool `json:"force"`
	// ThenStart is a server to start once the port is free.
	ThenStart string `json:"thenStart,omitempty"`
}

// KillOutcome is how a kill action ended, as its reply's code says.
type KillOutcome string

const (
	KillFree      KillOutcome = "free"      // the port is free (and thenStart was started)
	KillBusy      KillOutcome = "busy"      // still held after the wait; holder says by whom
	KillChanged   KillOutcome = "changed"   // the port is no longer held by the process the client saw
	KillCancelled KillOutcome = "cancelled" // a Stop, the shutdown or an upgrade ended it
	KillRefused   KillOutcome = "refused"   // a protected process, or another action on the port
)

// KillReply is a kill action's reply: code KillFree with 200, otherwise an
// error with 409 (400 for a refused one).
type KillReply struct {
	Code  KillOutcome `json:"code"`
	Error string      `json:"error,omitempty"`
	// Holder is the process on the port after a busy outcome.
	Holder *ports.Listener `json:"holder,omitempty"`
	// Server is thenStart's view after its start.
	Server *supervisor.View `json:"server,omitempty"`
}

// killSystem is what a kill action asks of the system; tests replace it.
type killSystem struct {
	// holder returns pid's listener on port, false when pid does not
	// listen there now.
	holder func(ctx context.Context, port, pid int) (ports.Listener, bool)
	// owner returns the process listening on port.
	owner func(ctx context.Context, port int) (ports.Listener, bool)
	// open holds the process pid while its start time is start.
	open func(pid int, start string) (signaller, bool)
	// listening reports whether something listens on port.
	listening func(port int) bool
	// start identifies the live process pid by its start time.
	start func(pid int) string
	// grace is how long the action waits for the port to be free, poll
	// the spacing of its checks meanwhile.
	grace, poll time.Duration
}

// signaller is a held process.
type signaller interface {
	Signal(sig syscall.Signal) error
	Close()
}

func hostKillSystem() killSystem {
	return killSystem{
		holder: func(ctx context.Context, port, pid int) (ports.Listener, bool) {
			for _, l := range ports.Sockets(ctx) {
				if l.Port == port && l.PID == pid {
					return l, true
				}
			}
			return ports.Listener{}, false
		},
		owner: ports.Owner,
		open: func(pid int, start string) (signaller, bool) {
			f, ok := supervisor.OpenForeign(pid, start)
			if !ok {
				return nil, false
			}
			return f, true
		},
		listening: ports.Listening,
		start:     supervisor.ProcessStart,
		grace:     killGrace,
		poll:      100 * time.Millisecond,
	}
}

// killAction is one kill action under way.
type killAction struct {
	port      int
	thenStart string
	// holderServer is the managed server the action stops as the port's
	// holder; a client Stop of it cancels the action too.
	holderServer string
	// starting is closed once the start of thenStart has returned; nil
	// until that start begins.
	starting chan struct{}
	ctx      context.Context
	cancel   context.CancelCauseFunc
}

// kills tracks the kill actions under way by port.
type kills struct {
	mu     sync.Mutex
	active map[int]*killAction
	// closed is why no kill action may begin: an upgrade in place or the
	// daemon's shutdown; "" while they may.
	closed string
}

var errKillCancelled = errors.New("cancelled")

// begin registers an action on port, refused while another one runs on it
// or actions are closed.
func (k *kills) begin(port int, thenStart string) (*killAction, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.closed != "" {
		return nil, errors.New(k.closed)
	}
	if k.active[port] != nil {
		return nil, fmt.Errorf("port %d is already being freed", port)
	}
	if k.active == nil {
		k.active = map[int]*killAction{}
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	a := &killAction{port: port, thenStart: thenStart, ctx: ctx, cancel: cancel}
	k.active[port] = a
	return a, nil
}

// end forgets a.
func (k *kills) end(a *killAction) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.active[a.port] == a {
		delete(k.active, a.port)
	}
	a.cancel(nil)
}

// stopping cancels the actions that a Stop of name makes moot: those on
// its ports (the configured one and, for a run started before a config
// change, the one it runs on; 0 for none), those that would start it and
// those stopping it as their holder. It takes the lock
// that act holds while it signals, so a Stop either cancels an action
// before its signal or comes after it, and it returns only once a start
// such an action began has returned, so the Stop that follows comes after
// that start and ends it.
func (k *kills) stopping(name string, on ...int) {
	k.mu.Lock()
	var starts []chan struct{}
	for _, a := range k.active {
		if a.thenStart == name || a.holderServer == name || slices.Contains(on, a.port) {
			a.cancel(fmt.Errorf("%w: %s was stopped", errKillCancelled, name))
			if a.starting != nil {
				starts = append(starts, a.starting)
			}
		}
	}
	k.mu.Unlock()
	for _, ch := range starts {
		<-ch
	}
}

// act runs step while a is not cancelled, under the lock stopping takes;
// false when it was cancelled first. step runs no subprocess: every Stop,
// the shutdown and an upgrade wait for that lock.
func (k *kills) act(a *killAction, step func()) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	if a.ctx.Err() != nil {
		return false
	}
	step()
	return true
}

// start runs a start unless a is cancelled first, without holding the
// lock while it runs (a start's preflight can take seconds): a Stop that
// cancels a meanwhile waits for it in stopping. False when a was
// cancelled first.
func (k *kills) start(a *killAction, start func()) bool {
	if !k.act(a, func() { a.starting = make(chan struct{}) }) {
		return false
	}
	defer close(a.starting)
	start()
	return true
}

// closeAll cancels every action and refuses new ones with why.
func (k *kills) closeAll(why string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.closed = why
	for _, a := range k.active {
		a.cancel(fmt.Errorf("%w: %s", errKillCancelled, why))
	}
}

// holdForUpgrade refuses new actions for an upgrade in place, unless one
// is under way: the upgrade is then refused with why. release lets
// actions begin again after an upgrade that did not happen.
func (k *kills) holdForUpgrade() (release func(), err error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.closed != "" {
		return nil, errors.New(k.closed)
	}
	for port := range k.active {
		return nil, fmt.Errorf("port %d is being freed; try again once that has finished", port)
	}
	const why = "the daemon is upgrading in place; try again in a moment"
	k.closed = why
	return func() {
		k.mu.Lock()
		defer k.mu.Unlock()
		if k.closed == why {
			k.closed = ""
		}
	}, nil
}

// EndKills cancels the kill actions under way and refuses new ones, for the
// daemon's shutdown.
func (s *Server) EndKills() { s.kills.closeAll("the daemon is shutting down") }

// cancelKills cancels the kill actions that a Stop or removal of the
// servers names makes moot, before that Stop or removal: the one point
// every such route passes through. Each server's ports are the configured
// one and the one its process runs on, which differ after a config change
// until it restarts, so call it before a config apply drops the server.
func (s *Server) cancelKills(names ...string) {
	for _, name := range names {
		var on []int
		if sv, ok := s.sup.Lookup(name); ok && sv.Port > 0 {
			on = append(on, sv.Port)
		}
		if v := s.view(name); v != nil && v.Port > 0 {
			on = append(on, v.Port)
		}
		s.kills.stopping(name, on...)
	}
}

// stopServer stops name for a client, cancelling the kill actions it makes
// moot first.
func (s *Server) stopServer(name string) error {
	s.cancelKills(name)
	return s.sup.Dismiss(name)
}

func (s *Server) killListener(w http.ResponseWriter, r *http.Request) {
	var body KillRequest
	if err := readJSON(r, &body); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	if body.Port <= 0 || body.PID <= 0 || body.Start == "" {
		fail(w, http.StatusBadRequest, errors.New("port, pid and start name the listener to stop"))
		return
	}
	if body.ThenStart != "" {
		if _, ok := s.sup.Lookup(body.ThenStart); !ok {
			fail(w, http.StatusNotFound, fmt.Errorf("unknown server %q", body.ThenStart))
			return
		}
	}
	a, err := s.kills.begin(body.Port, body.ThenStart)
	if err != nil {
		writeJSON(w, http.StatusConflict, KillReply{Code: KillRefused, Error: err.Error()})
		return
	}
	defer s.kills.end(a)
	reply := s.runKill(r.Context(), a, body) //nolint:contextcheck // the action's own context ends it; the request's is only for the lookups
	code := http.StatusOK
	switch reply.Code {
	case KillFree:
		if reply.Error != "" {
			code = http.StatusConflict
		}
	case KillRefused:
		code = http.StatusBadRequest
	default:
		code = http.StatusConflict
	}
	writeJSON(w, code, reply)
}

// runKill carries out a: the identity check, the signal or Stop, the wait
// for the port and the start that follows.
func (s *Server) runKill(ctx context.Context, a *killAction, body KillRequest) KillReply {
	sys := s.killSys
	cancelled := func() KillReply {
		return KillReply{Code: KillCancelled, Error: context.Cause(a.ctx).Error()}
	}
	changed := KillReply{Code: KillChanged, Error: fmt.Sprintf("port %d is no longer held by the process you saw (pid %d); nothing was stopped", body.Port, body.PID)}
	l, ok := sys.holder(ctx, body.Port, body.PID)
	if !ok {
		return changed
	}
	if name, run, managed := s.sup.ManagedRun(body.PID); managed { //nolint:contextcheck // one process sample, as the listeners route takes it
		// A server this daemon runs stops as a Stop would, so its restart
		// policy does not take the port back; only while its process is
		// the one the client saw, checked under the lock a cancellation
		// takes, right before the Stop, and only its run that holds that
		// process: a run started since is left alone. A cancellation after
		// that check still lets the holder's Stop run (it cannot be held
		// under the lock), but ends the wait and prevents thenStart.
		// The start time is read before the lock: ps must not hold up the
		// Stops that wait for it.
		started := sys.start(body.PID)
		same := false
		if !s.kills.act(a, func() {
			if same = started == body.Start; same {
				a.holderServer = name
			}
		}) {
			return cancelled()
		}
		if !same {
			return changed
		}
		err := s.sup.StopRun(name, run) //nolint:contextcheck // a Stop outlives the request, as from the stop route
		switch {
		case errors.Is(err, supervisor.ErrRunChanged):
			return changed
		case err != nil:
			return KillReply{Code: KillRefused, Error: err.Error()}
		}
	} else {
		if why := s.sup.Killable(l); why != "" {
			return KillReply{Code: KillRefused, Error: why}
		}
		proc, ok := sys.open(body.PID, body.Start)
		if !ok {
			return changed
		}
		defer proc.Close()
		// The pid may have left the port while the process was held.
		if _, ok := sys.holder(ctx, body.Port, body.PID); !ok {
			return changed
		}
		sig := syscall.SIGTERM
		if body.Force {
			sig = syscall.SIGKILL
		}
		var err error
		if !s.kills.act(a, func() { err = proc.Signal(sig) }) {
			return cancelled()
		}
		if err != nil {
			return KillReply{Code: KillRefused, Error: fmt.Sprintf("signal pid %d: %v", body.PID, err)}
		}
	}
	// The socket table that found the holder says when the port is free,
	// on any address; the loopback probe covers holders it cannot see,
	// such as another account's. The action's context and the grace
	// period bound the lookups: a client that hangs up does not make the
	// port look free, and a slow lookup does not stretch the wait. One
	// cut short by the grace period leaves the holder the last lookup
	// found.
	deadline := time.Now().Add(sys.grace)
	ctx, cancel := context.WithDeadline(a.ctx, deadline) //nolint:contextcheck // the action's own context, as for the lookups before; the request's ends with the client
	defer cancel()
	var last *ports.Listener
	held := func() (*ports.Listener, bool) {
		if h, ok := sys.owner(ctx, body.Port); ok && ctx.Err() == nil {
			last = &h
			return &h, true
		}
		if a.ctx.Err() != nil {
			return nil, false // cancelled: the loop answers so, without a probe
		}
		if ctx.Err() != nil {
			return last, true // the grace period ended first: still busy
		}
		return nil, sys.listening(body.Port)
	}
	for {
		h, busy := held()
		if a.ctx.Err() != nil {
			// Cancelled during the lookup: that, not the port, is the answer.
			return cancelled()
		}
		if !busy {
			break
		}
		if !time.Now().Before(deadline) {
			reply := KillReply{Code: KillBusy, Error: fmt.Sprintf("port %d is still busy", body.Port)}
			if h != nil {
				h.Start = sys.start(h.PID)
				reply.Holder = h
				reply.Error = fmt.Sprintf("port %d is still busy: %s (pid %d)", body.Port, h.Command, h.PID)
			}
			return reply
		}
		select {
		case <-a.ctx.Done():
			return cancelled()
		case <-time.After(sys.poll):
		}
	}
	if body.ThenStart == "" {
		if a.ctx.Err() != nil {
			return cancelled()
		}
		return KillReply{Code: KillFree}
	}
	var err error
	if !s.kills.start(a, func() { err = s.sup.Start(body.ThenStart, supervisor.StartOptions{Since: time.Now()}) }) { //nolint:contextcheck // a start outlives the request, as from the start route
		return cancelled()
	}
	reply := KillReply{Code: KillFree, Server: s.view(body.ThenStart)}
	if err != nil {
		reply.Error = fmt.Sprintf("port %d is free, but %s did not start: %v", body.Port, body.ThenStart, err)
	}
	return reply
}
