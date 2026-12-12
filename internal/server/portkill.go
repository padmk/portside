package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"syscall"
	"time"

	"github.com/padmk/portside/internal/ports"
	"github.com/padmk/portside/internal/supervisor"
)

// The kill action frees a port another process holds: POST
// /api/listeners/kill with the listener a client saw (port, pid and the
// process's identity token, supervisor.Procs). It is the only route by which the daemon signals a
// process it did not start; Start and Restart never do.
//
// Right before it signals, the action checks again that the same process
// still listens on the port. A plain request sends SIGTERM and waits up to
// killGrace for the port to be free; one with force sends SIGKILL. It never
// escalates on its own: a port still busy is reported with its holder, and
// the client may ask again with force. A holder that is a server this
// daemon runs gets an ordinary Stop (a temporary copy is dismissed) of the
// run the client saw, never of a run started since.
//
// The action ends with a verdict on the port and starts nothing: a client
// that frees a port for a server sends a Start of its own once the answer
// is free. It keeps no state between requests, so Stop, config apply and
// the shutdown have nothing of it to cancel.

// killGrace is how long a kill action waits for the port to be free.
const killGrace = 5 * time.Second

// KillRequest is a kill action's request.
type KillRequest struct {
	Port int `json:"port"`
	PID  int `json:"pid"`
	// Start is the process's identity token as the client saw it
	// (ports.Listener.Start), echoed back unchanged.
	Start string `json:"start"`
	// Force sends SIGKILL instead of SIGTERM.
	Force bool `json:"force"`
}

// killBody is a kill action's request as it is read: ThenStart is the
// field clients of API 2 sent to start a server once the port was free,
// refused before anything is signalled.
type killBody struct {
	KillRequest
	ThenStart json.RawMessage `json:"thenStart"`
}

// errThenStart refuses a kill request that still asks for a start.
var errThenStart = errors.New("thenStart is no longer supported: free the port, then start the server with a separate Start (POST /api/servers/{name}/start); nothing was stopped")

// KillOutcome is how a kill action ended, as its reply's code says.
type KillOutcome string

const (
	KillFree    KillOutcome = "free"    // the port is free
	KillBusy    KillOutcome = "busy"    // still held after the wait; holder says by whom
	KillChanged KillOutcome = "changed" // the port is no longer held by the process the client saw
	KillRefused KillOutcome = "refused" // a protected process, or a request the action does not take
)

// KillReply is a kill action's reply: code KillFree with 200, otherwise an
// error with 409 (400 for a refused one).
type KillReply struct {
	Code  KillOutcome `json:"code"`
	Error string      `json:"error,omitempty"`
	// Holder is the process on the port after a busy outcome.
	Holder *ports.Listener `json:"holder,omitempty"`
}

// killSystem is what a kill action asks of the system; tests replace it.
type killSystem struct {
	// holder returns pid's listener on port, false when pid does not
	// listen there now.
	holder func(ctx context.Context, port, pid int) (ports.Listener, bool)
	// owner returns the process listening on port.
	owner func(ctx context.Context, port int) (ports.Listener, bool)
	// listening reports whether something listens on port.
	listening func(port int) bool
	// procs identifies, holds and signals processes.
	procs supervisor.Procs
	// grace is how long the action waits for the port to be free, poll
	// the spacing of its checks meanwhile.
	grace, poll time.Duration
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
		owner:     ports.Owner,
		listening: ports.Listening,
		procs:     supervisor.HostProcs(),
		grace:     killGrace,
		poll:      100 * time.Millisecond,
	}
}

// asksStart reports whether a kill request's thenStart names a server to
// start ("" and null name none).
func (b killBody) asksStart() bool {
	t := string(b.ThenStart)
	return t != "" && t != "null" && t != `""`
}

func (s *Server) killListener(w http.ResponseWriter, r *http.Request) {
	var body killBody
	if err := readJSON(r, &body); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	if body.asksStart() {
		writeJSON(w, http.StatusBadRequest, KillReply{Code: KillRefused, Error: errThenStart.Error()})
		return
	}
	if body.Port <= 0 || body.PID <= 0 || body.Start == "" {
		fail(w, http.StatusBadRequest, errors.New("port, pid and start name the listener to stop"))
		return
	}
	reply := s.runKill(r.Context(), body.KillRequest)
	code := http.StatusOK
	switch reply.Code {
	case KillFree:
	case KillRefused:
		code = http.StatusBadRequest
	default:
		code = http.StatusConflict
	}
	writeJSON(w, code, reply)
}

// runKill carries out a kill action: the identity check, the signal or
// Stop, and the wait for the port, bounded by the grace period and the
// request (a client that hangs up ends the wait, which never makes the
// port look free).
func (s *Server) runKill(ctx context.Context, body KillRequest) KillReply {
	sys := s.killSys
	changed := KillReply{Code: KillChanged, Error: fmt.Sprintf("port %d is no longer held by the process you saw (pid %d); nothing was stopped", body.Port, body.PID)}
	l, ok := sys.holder(ctx, body.Port, body.PID)
	if !ok {
		return changed
	}
	if name, run, managed := s.sup.ManagedRun(body.PID); managed { //nolint:contextcheck // one process sample, as the listeners route takes it
		// A server this daemon runs stops as a Stop would, so its restart
		// policy does not take the port back; only while its process is
		// the one the client saw, and only its run that holds that
		// process: the loop refuses the Stop once another run is the
		// server's.
		if sys.procs.Token(body.PID) != body.Start {
			return changed
		}
		err := s.sup.DismissRun(name, run) //nolint:contextcheck // a Stop outlives the request, as from the stop route
		switch {
		case errors.Is(err, supervisor.ErrRunChanged):
			return changed
		case err != nil:
			return KillReply{Code: KillRefused, Error: err.Error()}
		}
	} else {
		proc, ok := sys.procs.Open(body.PID, body.Start)
		if !ok {
			return changed
		}
		defer proc.Close()
		// The command is read while the process is held: should the pid
		// pass on meanwhile, the signal below reaches nothing.
		l.Command = sys.procs.Command(body.PID)
		if l.Command == "" {
			// A process whose name cannot be read could be a protected
			// one: refused, never signalled.
			return KillReply{Code: KillRefused, Error: fmt.Sprintf("pid %d: its command could not be read; nothing was signalled", body.PID)}
		}
		if why := s.sup.Killable(l); why != "" {
			return KillReply{Code: KillRefused, Error: why}
		}
		// The pid may have left the port while the process was held.
		if _, ok := sys.holder(ctx, body.Port, body.PID); !ok {
			return changed
		}
		sig := syscall.SIGTERM
		if body.Force {
			sig = syscall.SIGKILL
		}
		if err := proc.Signal(sig); err != nil {
			return KillReply{Code: KillRefused, Error: fmt.Sprintf("signal pid %d: %v", body.PID, err)}
		}
	}
	return s.awaitFree(ctx, body.Port)
}

// awaitFree waits up to the grace period for port to be free. The socket
// table that found the holder says when the port is free, on any address;
// the loopback probe covers holders it cannot see, such as another
// account's. The grace period also bounds the lookups: a slow one is cut
// short and leaves the holder the last lookup found.
func (s *Server) awaitFree(req context.Context, port int) KillReply {
	sys := s.killSys
	deadline := time.Now().Add(sys.grace)
	ctx, cancel := context.WithDeadline(req, deadline)
	defer cancel()
	busy := func(h *ports.Listener, why string) KillReply {
		reply := KillReply{Code: KillBusy, Error: fmt.Sprintf("port %d is still busy%s", port, why)}
		if h != nil {
			// The command and directory shown belong to the token a force
			// kill names, or the holder has neither and no token. The
			// lookups keep to their own deadlines once the wait is over.
			id := sys.procs.IdentifyOne(context.WithoutCancel(req), *h)
			h = &id
			reply.Holder = h
			who := fmt.Sprintf("pid %d", h.PID)
			if h.Command != "" {
				who = fmt.Sprintf("%s (pid %d)", h.Command, h.PID)
			}
			reply.Error = fmt.Sprintf("port %d is still busy%s: %s", port, why, who)
		}
		return reply
	}
	var last *ports.Listener
	for {
		var cur *ports.Listener // the holder this round found, nil for one only the probe sees
		switch h, ok := sys.owner(ctx, port); {
		case ok && ctx.Err() == nil:
			cur, last = &h, &h
		case ctx.Err() != nil:
			cur = last
		case !sys.listening(port):
			return KillReply{Code: KillFree}
		}
		if req.Err() != nil {
			return busy(cur, " (the request ended before it was free)")
		}
		if !time.Now().Before(deadline) {
			return busy(cur, "")
		}
		select {
		case <-ctx.Done():
		case <-time.After(sys.poll):
		}
	}
}
