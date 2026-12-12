package host

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/padmk/portside/internal/paths"
	"github.com/padmk/portside/internal/supervisor/loop"
	"github.com/padmk/portside/internal/supervisor/shimclient"
)

// StopAllConfig is what StopAll is given. Its caller holds daemon.lock.
type StopAllConfig struct {
	Shims string
	// Servers are the configured servers and Image what state.json holds
	// (nil when missing or unreadable): the final save keeps their
	// records.
	Servers []loop.ServerDef
	Image   *loop.Image
	// Save writes an image durably; nil writes nothing.
	Save func(loop.Save) error
	// FireEffects is T4 for each run that ends; nil fires nothing.
	FireEffects func(Fired)
	// Deadline is the stop-all's one absolute deadline, armed when it
	// began (before a running daemon was asked to stop): the verdict is
	// failure only there.
	Deadline time.Time
}

// Survivor is a run stop-all could not show ended.
type Survivor struct {
	ID, Server string
	Port       int
	// Held: its shim answers.
	Held bool
	// Why is the reason it is left.
	Why string
	// Pids are its live processes: its group and its shim. Cmd is the
	// command its spec.json names, "" when unknown.
	Pids []int
	Cmd  string
}

// Verdict is what a stop-all concludes. It succeeded when Err is nil and
// Left is empty: no process of any run lives. Otherwise Left lists each
// run not known to have ended, and Err says why the stop-all failed.
// SaveErr is set when the final state was not written, which does not
// change the verdict: it is about processes.
type Verdict struct {
	Left    []Survivor
	Err     error
	SaveErr string
}

// OK reports whether the stop-all ended every run.
func (v Verdict) OK() bool { return v.Err == nil && len(v.Left) == 0 }

// StopAll is the stop-all of the holder of daemon.lock, whether a daemon
// ran before it or not (design 6.5): it sweeps the shims directory, builds
// a loop over the inventory that restores nothing, and runs Shutdown{All}
// with the stop-all's deadline. Its admission closes in the step that
// begins the stop-all, before any run could be created. Every run that
// proves its session is stopped through the ladder, from the rung its shim
// executed last; a run that is not proven is classified again until the
// deadline. The verdict is the loop's (loop.State.Left): what it still
// holds once every run was released, or at the deadline.
func StopAll(cfg StopAllConfig) Verdict {
	deadline := cfg.Deadline
	_ = shimclient.Sweep(cfg.Shims) // what it leaves is swept at the next start
	entries, err := shimclient.Inventory(cfg.Shims)
	if err != nil {
		return Verdict{Err: fmt.Errorf("read the run directories: %w", err)}
	}
	boot, _ := shimclient.BootID() // "": classify cannot tell a reboot from a loss
	h := New(Config{Shims: cfg.Shims, Boot: boot, Save: cfg.Save, FireEffects: cfg.FireEffects},
		loop.Config{Servers: cfg.Servers, Epoch: "stop-" + strconv.FormatInt(time.Now().UnixNano(), 36), Boot: boot},
		cfg.Image, entries)
	// The loop answers at the deadline; the host gets a moment more to
	// deliver that answer.
	o, askErr := h.Ask(deadline.Add(AnswerGrace), func(w loop.WaiterID) loop.Event {
		return loop.Shutdown{Waiter: w, All: true, Within: max(loop.Duration(time.Until(deadline)), 1)}
	})
	left, err := Call(h, time.Now().Add(AnswerGrace), (*Host).Left)
	closeErr := h.Close(time.Now().Add(time.Duration(loop.CloseWait) + AnswerGrace))
	v := Verdict{}
	if err != nil {
		// The host did not answer: every run counts as left.
		left = nil
		for _, e := range entries {
			left = append(left, loop.Leftover{ID: loop.RunID(e.ID), Server: e.Spec.Server, Port: e.Spec.Port, Why: "the stop-all could not read its state"})
		}
	}
	for _, l := range left {
		v.Left = append(v.Left, survivor(cfg.Shims, entries, l))
	}
	switch {
	case askErr != nil:
		v.Err = askErr
	case o.Kind == loop.SaveFailed && len(v.Left) == 0:
		v.SaveErr = o.Err
	case o.Kind != loop.OK && o.Kind != loop.SaveFailed:
		v.Err = errors.New(o.Err)
	}
	if v.Err == nil && len(v.Left) > 0 {
		v.Err = fmt.Errorf("%d runs did not stop", len(v.Left))
	}
	if closeErr != nil && v.SaveErr == "" && len(v.Left) == 0 && v.Err == nil {
		v.SaveErr = closeErr.Error()
	}
	return v
}

// survivor is the run l the stop-all lists, with its live processes and
// the command its spec names (from the inventory entries).
func survivor(shims string, entries []shimclient.Entry, l loop.Leftover) Survivor {
	s := Survivor{ID: string(l.ID), Server: l.Server, Port: l.Port, Held: l.Held, Why: l.Why}
	s.Pids = shimclient.LivePids(RunDir(shims, s.ID))
	for _, e := range entries {
		if e.ID == s.ID && e.Err == nil {
			s.Cmd = strings.Join(e.Spec.Argv, " ")
		}
	}
	return s
}

// Remaining lists the run directories left in stateDir, read-only, with
// their live processes: what a stop-all that could not take daemon.lock
// reports. Unreadable entries are listed with their run ID.
func Remaining(stateDir string) ([]Survivor, error) {
	shims := paths.ShimsDir(stateDir)
	entries, err := shimclient.Inventory(shims)
	if err != nil {
		return nil, err
	}
	out := make([]Survivor, 0, len(entries))
	for _, e := range entries {
		why := "not known to have ended"
		if e.Err != nil {
			why = "its spec.json cannot be read: " + e.Err.Error()
		}
		out = append(out, survivor(shims, entries, loop.Leftover{ID: loop.RunID(e.ID), Server: e.Spec.Server, Port: e.Spec.Port, Why: why}))
	}
	return out, nil
}

// UnreadableRuns lists, read-only, the run directories of stateDir whose
// spec.json cannot be read, which no daemon ties to a server or signals,
// with their live processes and command, in run ID order.
func UnreadableRuns(stateDir string) ([]Survivor, error) {
	shims := paths.ShimsDir(stateDir)
	entries, err := shimclient.Inventory(shims)
	if err != nil {
		return nil, err
	}
	var out []Survivor
	for _, e := range entries {
		if e.Err != nil {
			why := "its spec.json cannot be read: " + e.Err.Error()
			out = append(out, survivor(shims, entries, loop.Leftover{ID: loop.RunID(e.ID), Server: e.Spec.Server, Port: e.Spec.Port, Why: why}))
		}
	}
	return out, nil
}
