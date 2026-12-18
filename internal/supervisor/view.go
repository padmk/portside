package supervisor

import (
	"fmt"
	"net"
	"strconv"
	"time"

	"github.com/padmk/portside/internal/api"
	"github.com/padmk/portside/internal/logbuf"
	"github.com/padmk/portside/internal/paths"
	"github.com/padmk/portside/internal/supervisor/host"
	"github.com/padmk/portside/internal/supervisor/loop"
)

// GroupTargets returns the names of the servers a group action with verb
// applies to in each of groups, picked from the current state
// (api.GroupTargetNames).
func (s *Supervisor) GroupTargets(groups []string, verb string) ([]string, error) {
	return api.GroupTargetNames(s.Snapshot(0), groups, verb)
}

// Snapshot returns all servers in configuration order, each followed by
// its temporary copies, then the removed servers whose runs still end.
// daemonPort is used to build *.localhost alias URLs served by the
// daemon's proxy.
func (s *Supervisor) Snapshot(daemonPort int) []api.View {
	type icon struct{ dir, explicit string }
	s.mu.Lock()
	base, volatile := s.env.Cached(s.appliedLocked().OwnEnv)
	out := make([]api.View, 0, len(s.snap.Views))
	icons := make([]icon, 0, len(s.snap.Views))
	for _, lv := range s.snap.Views {
		r := s.recs[lv.Name]
		if lv.Dropped {
			// A removed server is shown from the run it still ends.
			m := s.metaIn(s.snap, lv.Run)
			if m == nil {
				continue
			}
			r = &rec{name: lv.Name, cfg: m.Def, logs: s.logBufs[lv.Name]}
			if r.logs == nil {
				r.logs = logbuf.NewMemoryLog()
			}
		}
		if r == nil {
			continue
		}
		out = append(out, s.viewLocked(r, lv, s.snap, daemonPort, base, volatile))
		icons = append(icons, icon{r.cfg.Dir, r.cfg.Icon})
	}
	s.mu.Unlock()
	// The icon lookup reads the file system, so it runs without the lock.
	for i, ic := range icons {
		out[i].HasIcon = iconPath(ic.dir, ic.explicit) != ""
	}
	return out
}

// viewStatus is the status clients see for the loop's view v whose run
// is info: a run whose child runs is starting until it is ready, and a
// task is never running, but starting while it runs.
func viewStatus(v loop.View, info host.RunInfo, task bool) api.Status {
	if v.Status == loop.Running && (task || !info.Ready && !v.Ready) {
		return api.Starting
	}
	return api.Status(v.Status)
}

// ReplyView is the view a reply to res shows: the record res answered for,
// with its run, status, port and readiness as the step that answered
// published them (Result), and the shell's samples only while they are
// of that run. False when res was not admitted for a record, or when the
// name no longer resolves to that record (it was replaced or removed
// since): a reply then says so instead of showing what holds the name
// now.
func (s *Supervisor) ReplyView(res Result, daemonPort int) (*api.View, bool) {
	if res.snap == nil || res.record == "" {
		return nil, false
	}
	var lv loop.View
	found := false
	for _, v := range res.snap.Views {
		if v.ID == res.record && !v.Dropped {
			lv, found = v, true
		}
	}
	if !found {
		return nil, false
	}
	s.mu.Lock()
	cur := s.recs[res.name]
	if cur == nil || cur.record != res.record {
		s.mu.Unlock()
		return nil, false
	}
	base, volatile := s.env.Cached(s.appliedLocked().OwnEnv)
	r := *cur
	later := r.boundRun != lv.Run
	if later {
		// The samples and readiness time are of a run that followed.
		r.runDiagnostics = runDiagnostics{boundRun: lv.Run}
	}
	v := s.viewLocked(&r, lv, res.snap, daemonPort, base, volatile)
	s.mu.Unlock()
	if later {
		v.Tail = nil // the name's output goes on with that run's
	}
	v.HasIcon = iconPath(r.cfg.Dir, r.cfg.Icon) != ""
	return &v, true
}

// viewLocked is the public view of record r, whose loop view is lv in
// snap.
func (s *Supervisor) viewLocked(r *rec, lv loop.View, snap *host.Snapshot, daemonPort int, base []string, volatile map[string]bool) api.View {
	c := r.cfg
	info, live := snap.Runs[lv.Run]
	live = live && (info.Phase == loop.Live || info.Phase == loop.Spawning)
	meta := s.metaIn(snap, lv.Run)
	// A live process keeps the port and path it was started with until a
	// restart applies an edit (reported as Stale).
	active := c
	if live && meta != nil {
		active = meta.Def
	}
	if live {
		active.Port = info.Port
	}
	status := viewStatus(lv, info, c.Oneshot)
	lost := live && info.Ready && info.Lost != ""
	unready := status == api.Running && lost && !r.missingSince.IsZero() && time.Since(r.missingSince) >= listenerLossDelay
	v := api.View{
		Name:       lv.Name,
		Group:      c.Group,
		Dir:        c.Dir,
		DirDisplay: paths.ShortenHome(c.Dir),
		Cmd:        c.Cmd,
		Port:       active.Port,
		PortAuto:   c.PortAuto,
		Status:     status,
		Unready:    unready,
		Note:       lv.Note,
		Listening:  r.listening,
		// A due automatic restart is announced until its start begins.
		RestartPending: lv.RestartPending && !lv.Starting && lv.Status != loop.Starting,
		CanStart:       lv.CanStart,
		CanStop:        lv.CanStop,
		CanRestart:     lv.CanRestart,
		ListenPorts:    append([]int(nil), r.listenPorts...),
		External:       r.external,
		Removed:        lv.Dropped,
		Enabled:        c.Enabled,
		DependsOn:      c.DependsOn,
		Restart:        c.Restart,
		Restarts:       lv.Retries,
		CPU:            r.cpu,
		Mem:            r.mem,
		Wanted:         lv.Wanted,
		Tail:           r.logs.Tail(6, 240),
		LAN:            c.LAN,
		Oneshot:        c.Oneshot,
		Done:           lv.Done,
	}
	if unready {
		v.Note = info.Lost
	}
	if v.RestartPending && !r.restartAt.IsZero() {
		// Whole seconds, rounded up: a restart under a second away says 1s.
		left := max(time.Until(r.restartAt), 0)
		left = (left + time.Second - 1).Truncate(time.Second)
		v.Note += fmt.Sprintf("%s %d of %d in %s", restartingNote, max(lv.Retries, 1), loop.MaxRetries, left)
	}
	if live && info.Running {
		v.PID = info.PGID
	}
	if live && meta != nil {
		v.Tool = meta.Tool
		v.Stale = status != api.Stopping && !lv.Dropped && r.stale(meta, s.appliedLocked(), base, volatile)
	}
	// A forwarded port answers from the other computer, not from a local
	// process the last sample may still name, and the rules follow.
	if v.ForwardedFrom = s.forwardedFromLocked(r, live); v.ForwardedFrom != "" {
		v.External = nil
	}
	v.Watch = c.Watch.Patterns()
	if r.watch != nil && r.watch.over {
		v.Note = joinNote(v.Note, watchNote(s.watchLimit))
	}
	if scheduled(r, lv) {
		v.Schedule = c.Schedule.String()
		if lv.Schedule.Next != 0 && c.Enabled {
			t := clockOf(lv.Schedule.Next)
			v.NextRun = &t
		}
		if lv.Schedule.Last != 0 {
			t := clockOf(lv.Schedule.Last)
			v.LastRun = &t
		}
	}
	if r.temp != nil {
		v.Temporary, v.Origin, v.Worktree = true, r.temp.Origin, r.temp.Worktree
	}
	if live {
		v.Exposure = r.exposure
		v.NetworkWarning = NetworkWarning(r.exposure, c.LAN)
		if v.NetworkWarning {
			v.Kind = r.kind
		}
		v.CPUHistory = append([]float64(nil), r.hist.cpu...)
		v.MemHistory = append([]int64(nil), r.hist.mem...)
	}
	if active.Port > 0 {
		v.URL = "http://" + net.JoinHostPort(loopbackHost(r.listenHost), strconv.Itoa(active.Port)) + c.Open
		v.Alias = "http://" + lv.Name + ".localhost"
		if daemonPort != 80 {
			v.Alias += ":" + strconv.Itoa(daemonPort)
		}
		v.Alias += c.Open
	}
	if w := s.watches[lv.Run]; live && w != nil && !w.started.IsZero() {
		t := w.started
		v.StartedAt = &t
	}
	if live && !r.readyAt.IsZero() && r.boundRun == lv.Run {
		t := r.readyAt
		v.ReadyAt = &t
	}
	if !live && lv.LastExit.Known {
		code := lv.LastExit.Code
		v.ExitCode = &code
		if lv.LastExit.At != 0 {
			t := clockOf(lv.LastExit.At)
			v.ExitedAt = &t
		}
	}
	return v
}

// restartingNote starts the part of a note that announces an automatic
// restart.
const restartingNote = ", restart"

// forwardedFromLocked returns the computer a stopped server's port is
// forwarded to, or "".
func (s *Supervisor) forwardedFromLocked(r *rec, live bool) string {
	if s.forwarded == nil || live || r.cfg.Port <= 0 {
		return ""
	}
	name, _ := s.forwarded(r.cfg.Port)
	return name
}
