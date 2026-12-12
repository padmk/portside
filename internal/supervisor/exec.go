package supervisor

import (
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/padmk/portside/internal/shim"
	"github.com/padmk/portside/internal/shim/core"
	"github.com/padmk/portside/internal/supervisor/loop"
	"github.com/padmk/portside/internal/supervisor/runview"
	"github.com/padmk/portside/internal/supervisor/shimclient"
)

// The executor carries out the loop's effects on the machine. Each effect
// runs once and answers with exactly one result event: on the host
// goroutine when it only changes the host's maps or closes a descriptor
// (the result goes to host.ready), on a goroutine of its own otherwise
// (the result is posted). It decides nothing: every precondition was
// checked by the step that emitted the effect, and the loop applies or
// drops each result.

func runDir(shims string, run loop.RunID) string { return filepath.Join(shims, run) }

// carry carries out one effect. Host goroutine.
func (h *host) carry(e loop.Effect) {
	switch x := e.(type) {
	case loop.Arm:
		h.arm(x.ID, x.After)
	case loop.Save:
		h.async(func() loop.Event {
			var text string
			if h.cfg.Save != nil {
				if err := h.cfg.Save(x); err != nil {
					text = err.Error()
				}
			}
			return loop.Saved{ID: x.ID, Err: text}
		})
	case loop.WriteSignal:
		c, ok := h.conns[x.Conn]
		if !ok {
			h.ready = append(h.ready, loop.RunResult{ID: x.ID})
			return
		}
		h.async(func() loop.Event {
			if c.conn.Signal(x.N, x.Sig) != nil {
				// A failed write ends the connection; its reader posts
				// the end.
				_ = c.conn.Close()
			}
			return loop.RunResult{ID: x.ID}
		})
	case loop.CloseConn:
		if c, ok := h.conns[x.Conn]; ok {
			_ = c.conn.Close()
			delete(h.conns, x.Conn)
		}
		h.ready = append(h.ready, loop.RunResult{ID: x.ID})
	case loop.Discard:
		st := h.staged[x.Run]
		delete(h.staged, x.Run)
		h.async(func() loop.Event {
			if st != nil {
				st.Discard()
			}
			return loop.RunResult{ID: x.ID}
		})
	case loop.Retire:
		st := h.staged[x.Run]
		delete(h.staged, x.Run)
		h.async(func() loop.Event {
			if st != nil {
				st.CloseLock()
			}
			return loop.Retired{ID: x.ID, Err: errorText(shimclient.Retire(h.cfg.Shims, x.Run))}
		})
	case loop.Log:
		log.Print(x.Text)
		h.ready = append(h.ready, loop.RunResult{ID: x.ID})
	case loop.StartFailed:
		v, _ := viewNamed(h.st.Views(), x.Server)
		h.async(func() loop.Event {
			if h.cfg.StartFailed != nil {
				h.cfg.StartFailed(x, v)
			}
			return loop.RunResult{ID: x.ID}
		})
	case loop.Stage:
		h.stage(x)
	case loop.RunEffect:
		h.runEffect(x.ID, x.E)
	default:
		// Every effect is answered, one the executor does not know too.
		h.ready = append(h.ready, loop.RunResult{ID: e.EffectID()})
	}
}

// async runs f on a goroutine and posts the event it returns.
func (h *host) async(f func() loop.Event) {
	go func() {
		ev := f()
		h.post(func() { h.step(ev) })
	}()
}

// runEffect carries out one of the run view's effects of a run.
func (h *host) runEffect(id loop.EffectID, e runview.Effect) {
	result := func(ev runview.Event) loop.Event { return loop.RunResult{ID: id, Ev: ev} }
	run := runview.RunOf(e)
	dir := runDir(h.cfg.Shims, run)
	switch x := e.(type) {
	case runview.Publish:
		st := h.staged[run]
		h.async(func() loop.Event {
			out := runview.PublishedOK
			if st == nil || st.Publish() != nil {
				out = runview.PublishFailed
			}
			return result(runview.PublishDone{Lane: x.Lane, Outcome: out})
		})
	case runview.Launch:
		h.launch(id, x, h.staged[run])
		delete(h.staged, run)
	case runview.ProbeRun:
		h.async(func() loop.Event {
			in, _ := shimclient.Probe(dir, h.cfg.Boot)
			return result(runview.Probed{Try: x.Try, Inputs: in})
		})
	case runview.Dial:
		go h.dial(id, x.Try, dir)
	case runview.CreateReady:
		h.async(func() loop.Event {
			created, _ := shimclient.CreateReady(dir, time.Now()) // created with a failed sync still fires on_recover
			return result(runview.ReadyCreated{Lane: x.Lane, OK: created})
		})
	case runview.FireRecover:
		r, _ := h.st.Run(run)
		h.async(func() loop.Event {
			if h.cfg.FireRecover != nil {
				h.cfg.FireRecover(r)
			}
			return result(nil)
		})
	case runview.ReadLog:
		// T1: the display reads the ended run's output to its end (the
		// final drain), after which the run's output is final; the ready
		// scan stops.
		var (
			display, ready *shimclient.Follower
			out            *runOutput
		)
		if r := h.runs[run]; r != nil {
			display, ready, out = r.display, r.ready, r.out
		}
		h.async(func() loop.Event {
			ready.Halt()
			display.Finish()
			out.end(EndRunEnded)
			return result(runview.LogRead(x))
		})
	case runview.CreateSettled:
		h.async(func() loop.Event {
			// Created, or found by the retry after a failed sync: F4 exists.
			_, err := shimclient.CreateSettled(dir)
			return result(runview.SettledCreated{Lane: x.Lane, OK: err == nil})
		})
	case runview.FireEffects:
		f := fired{E: x}
		f.Run, _ = h.st.Run(run)
		f.View, _ = viewNamed(h.st.Views(), x.Server)
		h.async(func() loop.Event {
			if h.cfg.FireEffects != nil {
				h.cfg.FireEffects(f)
			}
			return result(runview.Fired{Lane: x.Lane})
		})
	case runview.Remove:
		h.async(func() loop.Event {
			shimclient.Remove(h.cfg.Shims, run)
			return result(nil)
		})
	default:
		h.ready = append(h.ready, result(nil))
	}
}

// stage is d1: the spec is built from the launch the run was admitted
// with, the directory staged and locked, and the display follows the
// server's output from its current end, which is where the run's own
// output begins. The run's output exists from here, so a terminal stream
// can bind to the run while it is staged; the staged directory and the
// display come back with the result.
func (h *host) stage(x loop.Stage) {
	out := newRunOutput()
	h.runs[x.Run] = &hostRun{out: out}
	var build func() (shim.Spec, *loop.StageFailure)
	if h.cfg.Spec != nil {
		// Bind the record before the spec probe can report a port holder.
		h.publish()
		build = h.cfg.Spec(x.Run, x.Launch)
	}
	go func() {
		var (
			spec shim.Spec
			st   *shimclient.Staged
			fail *loop.StageFailure
		)
		switch {
		case h.cfg.LaunchErr != nil:
			fail = &loop.StageFailure{Text: h.cfg.LaunchErr.Error()}
		case build == nil:
			fail = &loop.StageFailure{Text: "the server has no definition"}
		default:
			spec, fail = build()
		}
		if fail == nil {
			spec.ID, spec.Record, spec.Server, spec.Port = x.Run, string(x.Launch.Record), x.Launch.Name, x.Launch.Port
			spec.Proto, spec.Boot, spec.Launcher = core.Proto, h.cfg.Boot, h.cfg.Launcher.Mode
			var err error
			if st, err = shimclient.Stage(h.cfg.Shims, spec); err != nil {
				fail = &loop.StageFailure{Text: err.Error()}
			}
		}
		var display *shimclient.Follower
		if fail == nil && h.cfg.Output != nil {
			history, _, live := h.sinks(x.Run, x.Launch.Name, out)
			display = shimclient.Display(spec, history, live)
		}
		keep := func() {
			if fail == nil {
				h.staged[x.Run] = st
				if r := h.runs[x.Run]; r != nil {
					r.spec, r.display = spec, display
				} else {
					display.Halt()
				}
			}
		}
		// drop runs on the host goroutine, so the removal of the staged
		// directory, which is file work, runs on a goroutine of its own.
		drop := func() {
			if st != nil {
				display.Halt()
				go st.Discard()
			}
		}
		res := loop.RunResult{ID: x.ID, Ev: runview.Staged{Lane: runview.Lane{Run: x.Run}, OK: fail == nil}, Fail: fail}
		posted := h.post(func() { h.answer(x.ID, res, keep, drop) })
		if !posted {
			drop()
		}
	}()
}

// launch is d3. The fork's result comes first; the shim's end, waited for
// so it does not stay a zombie, after it as a frame.
func (h *host) launch(id loop.EffectID, x runview.Launch, st *shimclient.Staged) {
	go func() {
		var proc *os.Process
		if st != nil {
			proc, _ = h.cfg.Launcher.Start(h.cfg.Exe, st) // a failed fork is written to shim.log
		}
		h.post(func() { h.step(loop.RunResult{ID: id, Ev: runview.ShimForked{Lane: x.Lane, OK: proc != nil}}) })
		if proc == nil {
			return
		}
		_, _ = proc.Wait() // a hint only: classify reads the facts
		h.post(func() { h.step(loop.Frame{Ev: runview.ChildExited(x)}) })
	}()
}

// dial connects with hello. The connection is registered with Dialed, and
// then this goroutine reads it: every frame and its end are posted in
// order after Dialed.
func (h *host) dial(id loop.EffectID, t runview.Try, dir string) {
	conn, err := shimclient.Dial(h.ctx, dir)
	if err == nil {
		if err = conn.Hello(); err != nil {
			_ = conn.Close() // never used
		}
	}
	if err != nil {
		h.post(func() { h.step(loop.RunResult{ID: id, Ev: runview.Dialed{Try: t}}) })
		return
	}
	n := h.connSeq.Add(1)
	keep := func() { h.conns[n] = hostConn{run: t.Run, conn: conn} }
	drop := func() { _ = conn.Close() }
	if !h.post(func() {
		h.answer(id, loop.RunResult{ID: id, Ev: runview.Dialed{Try: t, Conn: n}}, keep, drop)
	}) {
		_ = conn.Close() // the host ended
		return
	}
	on := runview.On{Lane: t.Lane, Conn: n}
	for {
		f, err := conn.Read()
		var ev runview.Event
		switch f := f.(type) {
		case shimclient.Status:
			ev = runview.StatusFrame{On: on, Status: f.Status}
		case shimclient.Ack:
			ev = runview.AckFrame{On: on, N: f.N, Result: f.Result}
		case shimclient.Error:
			ev = runview.ErrorFrame{On: on, Version: f.Version()}
		}
		if err != nil {
			ev = runview.EOF{On: on}
		}
		posted := h.post(func() {
			if _, ok := ev.(runview.StatusFrame); ok {
				// A status carries a new output cursor.
				if r := h.runs[t.Run]; r != nil {
					r.display.Poke()
					r.ready.Poke()
				}
			}
			if _, ok := ev.(runview.EOF); ok {
				if c, ok := h.conns[n]; ok && c.conn == conn {
					_ = conn.Close()
					delete(h.conns, n)
				}
			}
			h.step(loop.Frame{Ev: ev})
		})
		if err != nil || !posted {
			_ = conn.Close()
			return
		}
	}
}

// errorText is err's message, "" for no error.
func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
