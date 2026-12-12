package supervisor

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/padmk/portside/internal/config"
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
	FireEffects func(fired)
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

// stopAllWait is the bound of a stop-all of the configured servers and
// the temporary copies: the stop ladder of the longest grace (at least
// the default), then the shutdown's margin (a daemon asked to stop first
// detaches, and every run is classified again) and Close.
func stopAllWait(servers, copies []config.Server) time.Duration {
	grace := time.Duration(loop.DefaultGrace)
	for _, sv := range slices.Concat(servers, copies) {
		grace = max(grace, sv.Stop)
	}
	return grace + time.Duration(loop.TermWait+loop.KillWait+loop.StopMargin+loop.ShutdownMargin+loop.CloseWait)
}

// StopAllWait is how long a stop-all of the state directory stateDir with
// the configuration cfg may take, from when it begins. It reads the
// temporary copies from state.json and writes nothing.
func StopAllWait(cfg *config.Config, stateDir string) time.Duration {
	var copies []config.Server
	st, _, _ := readStateFile(statePath(stateDir)) // an unreadable file adds no copy
	for _, t := range st.Temporary {
		if d, err := decodeTemporary(string(t.Definition)); err == nil {
			copies = append(copies, d.Config)
		}
	}
	return stopAllWait(cfg.Servers, copies)
}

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
	h := newHost(hostConfig{Shims: cfg.Shims, Boot: boot, Save: cfg.Save, FireEffects: cfg.FireEffects},
		loop.Config{Servers: cfg.Servers, Epoch: "stop-" + strconv.FormatInt(time.Now().UnixNano(), 36), Boot: boot},
		cfg.Image, entries)
	// The loop answers at the deadline; the host gets a moment more to
	// deliver that answer.
	o, askErr := h.ask(deadline.Add(answerGrace), func(w loop.WaiterID) loop.Event {
		return loop.Shutdown{Waiter: w, All: true, Within: max(loop.Duration(time.Until(deadline)), 1)}
	})
	left, err := call(h, time.Now().Add(answerGrace), func(h *host) []loop.Leftover { return h.st.Left() })
	closeErr := h.close(time.Now().Add(time.Duration(loop.CloseWait) + answerGrace))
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
	s.Pids = shimclient.LivePids(runDir(shims, s.ID))
	for _, e := range entries {
		if e.ID == s.ID && e.Err == nil {
			s.Cmd = strings.Join(e.Spec.Argv, " ")
		}
	}
	return s
}

// StopAllIn is StopAll for the state directory stateDir and the
// configuration cfg, until deadline: what `daemon stop --all`, `service
// uninstall` and a daemon started while the stop marker says `all` run,
// holding daemon.lock. The final save writes state.json as a daemon
// would.
func StopAllIn(cfg *config.Config, stateDir string, deadline time.Time) Verdict {
	s := &Supervisor{state: statePath(stateDir)}
	img := s.load(cfg)
	if !s.hasImage {
		img = nil
	}
	return StopAll(StopAllConfig{Shims: paths.ShimsDir(stateDir), Servers: configuredDefs(cfg), Image: img, Save: s.save, Deadline: deadline})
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

// PurgeRuns removes the shims directory of stateDir: uninstall does, as
// the holder of daemon.lock, once a stop-all succeeded.
func PurgeRuns(stateDir string) error {
	return removeAllUnder(stateDir, paths.ShimsDir(stateDir))
}

// removeAllUnder removes dir, which must be a strict descendant of root.
func removeAllUnder(root, dir string) error {
	rel, err := filepath.Rel(root, dir)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
		return fmt.Errorf("refusing to remove %s: not inside %s", dir, root)
	}
	return os.RemoveAll(dir)
}
