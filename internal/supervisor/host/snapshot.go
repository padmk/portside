package host

import (
	"maps"
	"slices"

	"github.com/padmk/portside/internal/shim/core"
	"github.com/padmk/portside/internal/supervisor/loop"
)

// Snapshot is the host's state as readers see it, published after
// every input the host handled that changed it. Changed is closed when a
// newer snapshot replaces it.
type Snapshot struct {
	// Applied is the configuration the views were made under, with its
	// revision and error.
	Applied loop.AppliedConfig
	Views   []loop.View
	// Runs are the runs the views name.
	Runs    map[loop.RunID]RunInfo
	Closed  bool
	changed chan struct{}
}

// RunInfo is what readers see of a run: plain values.
type RunInfo struct {
	Server string
	// Record is the record the run belongs to.
	Record loop.RecordID
	Phase  loop.Phase
	// Held: a proven session; Running: its last status shows the child
	// running, PGID its process group.
	Held, Running bool
	PGID          int
	Port          int
	// Ready is the run view's readiness latch; Lost why a ready run
	// stopped answering.
	Ready bool
	Lost  string
	// Stopping: a stop is under way; Expired: its deadline passed with
	// the run still there.
	Stopping, Expired bool
	// Meta is the shell's part of the run's spec.
	Meta string
}

// view returns the view of the record name resolves to, else of a
// dropped record of that name.
func (s *Snapshot) View(name string) (loop.View, bool) { return viewNamed(s.Views, name) }

func viewNamed(views []loop.View, name string) (loop.View, bool) {
	var found loop.View
	ok := false
	for _, v := range views {
		if v.Name == name && (!ok || found.Dropped) {
			found, ok = v, true
		}
	}
	return found, ok
}

// NewSnapshot is a snapshot of views, the runs they name and the
// configuration they were made under, current until Supersede.
func NewSnapshot(applied loop.AppliedConfig, views []loop.View, runs map[loop.RunID]RunInfo, closed bool) *Snapshot {
	return &Snapshot{Applied: applied, Views: views, Runs: runs, Closed: closed, changed: make(chan struct{})}
}

// Supersede says a newer snapshot replaces s: Changed is closed.
func (s *Snapshot) Supersede() { close(s.changed) }

// Changed is closed once a newer snapshot is published.
func (s *Snapshot) Changed() <-chan struct{} { return s.changed }

func (h *Host) publish() {
	next := NewSnapshot(h.st.Applied(), h.st.Views(), map[loop.RunID]RunInfo{}, h.st.Closed())
	for _, v := range next.Views {
		if r, ok := h.st.Run(v.Run); ok {
			info := RunInfo{
				Server: r.Server, Record: r.Record, Phase: r.Phase, Held: r.Held, Running: r.Held && r.Snap.Phase == core.Running,
				PGID: r.Snap.PGID, Port: r.Def.Port, Ready: r.Ready, Lost: r.Lost,
				Stopping: r.Stop != nil, Expired: r.Stop != nil && r.Stop.Expired,
			}
			if hr := h.runs[r.ID]; hr != nil {
				info.Meta = string(hr.spec.Meta)
			}
			next.Runs[r.ID] = info
		}
	}
	prev := h.snap.Load()
	if prev != nil && prev.Closed == next.Closed && prev.Applied == next.Applied && slices.Equal(prev.Views, next.Views) && maps.Equal(prev.Runs, next.Runs) {
		return
	}
	h.snap.Store(next)
	if prev != nil {
		prev.Supersede()
	}
	if h.cfg.Changed != nil {
		h.cfg.Changed(next)
	}
}

// snapshot is the last published snapshot.
func (h *Host) Snapshot() *Snapshot { return h.snap.Load() }
