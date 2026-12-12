package host

import (
	"strings"
	"time"

	"github.com/padmk/portside/internal/shim"
	"github.com/padmk/portside/internal/supervisor/loop"
	"github.com/padmk/portside/internal/supervisor/shimclient"
)

// runState is what the host keeps of a run beside the loop: its spec, its
// output followers and its own output for the terminal streams bound to
// it. A run being staged has its output but no spec or display yet.
type runState struct {
	spec    shim.Spec
	display *shimclient.Follower
	ready   *shimclient.Follower
	out     *RunOutput
}

// halt stops following a run the loop forgot; its output is final.
func (r *runState) halt() {
	r.display.Halt()
	r.ready.Halt()
	r.out.end(EndRunEnded)
}

// detach stops following a run that goes on without this daemon: the
// display first reads what the run has written so far, then the run's
// streams end as detached, never as ended.
func (r *runState) detach() {
	r.ready.Halt()
	r.display.Finish()
	r.out.end(EndDetached)
}

// withRunTail is o with the last lines of the run that ended or failed
// it (Outcome.Run): that run's own output, final once its end is known.
func (h *Host) withRunTail(o loop.Outcome) loop.Outcome {
	hr := h.runs[o.Run]
	if o.Run == "" || o.Kind == loop.OK || hr == nil {
		return o
	}
	if tail := hr.out.lb.Tail(5, 240); len(tail) > 0 {
		o.Err = strings.TrimSpace(o.Err + "\n" + strings.Join(tail, "\n"))
	}
	return o
}

// Dir is the run directory of run.
func (h *Host) Dir(run loop.RunID) string { return RunDir(h.cfg.Shims, run) }

// Left is what the loop still holds of every run (loop.State.Left). Host
// goroutine only.
func (h *Host) Left() []loop.Leftover { return h.st.Left() }

// terminal is the connection a terminal stream bound to run of record rec
// writes to: the one the loop admits for that run now (loop.Terminal),
// nil when it admits none. Host goroutine only.
func (h *Host) Terminal(rec loop.RecordID, run loop.RunID) *shimclient.Conn {
	n, ok := h.st.Terminal(rec, run)
	if !ok {
		return nil
	}
	c, ok := h.conns[n]
	if !ok || c.run != run {
		return nil
	}
	return c.conn
}

// output is run's own output, for a terminal stream bound to it, while
// the loop holds the run for record rec; nil otherwise. Host goroutine
// only.
func (h *Host) Output(rec loop.RecordID, run loop.RunID) *RunOutput {
	r, ok := h.st.Run(run)
	hr := h.runs[run]
	if !ok || r.Record != rec || hr == nil {
		return nil
	}
	return hr.out
}

// clearOutput empties the own output of every run the loop holds for
// record rec. Host goroutine only.
func (h *Host) ClearOutput(rec loop.RecordID) {
	for id, hr := range h.runs {
		if r, ok := h.st.Run(id); ok && r.Record == rec {
			hr.out.lb.Clear()
		}
	}
}

// watchReady scans run's output for its ready_log line from child.json's
// logStart; matched runs once, on the follower's goroutine, for the
// first line match accepts. It reads the run's files on the caller's
// goroutine and waits for the host until deadline.
func (h *Host) WatchReady(deadline time.Time, run loop.RunID, match func(line string) bool, matched func()) error {
	spec, err := Call(h, deadline, func(h *Host) *shim.Spec {
		// A run still being staged has no spec yet; it is not running either.
		if r := h.runs[run]; r != nil && r.ready == nil && r.spec.ID != "" {
			spec := r.spec
			return &spec
		}
		return nil
	})
	if err != nil {
		return err
	}
	if spec == nil {
		return nil // gone, or scanned already
	}
	f, err := shimclient.WatchReady(RunDir(h.cfg.Shims, run), *spec, match, matched)
	if err != nil {
		return err
	}
	kept, err := Call(h, deadline, func(h *Host) bool {
		if r := h.runs[run]; r != nil && r.ready == nil && r.spec.ID != "" {
			r.ready = f
			return true
		}
		return false
	})
	if err != nil || !kept {
		f.Halt() // a follower installed after the deadline is halted with its run
	}
	return err
}

// sinks are the display sinks of run: history takes the server's earlier
// output for its log, own the part of that history the run wrote itself,
// for out, and live what the run writes from now on, for both.
func (h *Host) sinks(run loop.RunID, server string, out *RunOutput) (history, own, live func([]byte)) {
	put := h.cfg.Output
	history = func(p []byte) { put(run, server, p, true) }
	own = func(p []byte) { out.lb.AppendHistory(p) }
	live = func(p []byte) {
		put(run, server, p, false)
		_, _ = out.lb.Write(p)
	}
	return history, own, live
}
