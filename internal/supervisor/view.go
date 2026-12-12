package supervisor

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/logbuf"
	"github.com/padmk/portside/internal/paths"
	"github.com/padmk/portside/internal/ports"
	"github.com/padmk/portside/internal/supervisor/loop"
)

// View is the public, JSON-serialisable state of one server.
type View struct {
	Name       string `json:"name"`
	Group      string `json:"group,omitempty"`
	Dir        string `json:"dir"`
	DirDisplay string `json:"dirDisplay"`
	Cmd        string `json:"cmd"`
	Port       int    `json:"port"`
	PortAuto   bool   `json:"portAuto,omitempty"`
	URL        string `json:"url,omitempty"`
	Alias      string `json:"alias,omitempty"`
	Status     Status `json:"status"`
	// Unready marks a running server whose port or health check has failed
	// for listenerLossDelay; it is not restarted, and its note says why.
	Unready bool `json:"unready,omitempty"`
	// Oneshot marks a task, which runs to completion; it is never running,
	// but starting while it runs. Done marks a task whose last run exited
	// with code 0 (status exited).
	Oneshot bool `json:"oneshot,omitempty"`
	Done    bool `json:"done,omitempty"`
	// Schedule is the crontab expression that starts the server; NextRun
	// is when it next does (absent while disabled), LastRun when the
	// latest scheduled run began. Temporary copies have none.
	Schedule string     `json:"schedule,omitempty"`
	NextRun  *time.Time `json:"nextRun,omitempty"`
	LastRun  *time.Time `json:"lastRun,omitempty"`
	// Watch holds the file patterns, relative to Dir, whose changes
	// restart the server.
	Watch          []string   `json:"watch,omitempty"`
	Note           string     `json:"note,omitempty"`
	PID            int        `json:"pid,omitempty"`
	StartedAt      *time.Time `json:"startedAt,omitempty"`
	ReadyAt        *time.Time `json:"readyAt,omitempty"`
	ExitedAt       *time.Time `json:"exitedAt,omitempty"`
	ExitCode       *int       `json:"exitCode,omitempty"`
	RestartPending bool       `json:"restartPending"`
	// StartFollows marks a stopping server that starts again once its
	// process exits: the stop is a Restart's, or a Restart was asked for
	// meanwhile. A Stop cancels that start.
	StartFollows bool            `json:"startFollows,omitempty"`
	ListenPorts  []int           `json:"listenPorts,omitempty"`
	Listening    bool            `json:"listening"`
	External     *ports.Listener `json:"external,omitempty"`
	Stale        bool            `json:"stale,omitempty"`
	Removed      bool            `json:"removed,omitempty"`
	Enabled      bool            `json:"enabled"`
	DependsOn    []string        `json:"dependsOn,omitempty"`
	Restart      string          `json:"restart"`
	Restarts     int             `json:"restarts,omitempty"`
	CPU          float64         `json:"cpu"`
	Mem          int64           `json:"mem"`
	CPUHistory   []float64       `json:"cpuHistory,omitempty"`
	MemHistory   []int64         `json:"memHistory,omitempty"`
	HasIcon      bool            `json:"hasIcon"`
	Tail         []string        `json:"tail"` // last few plain output lines
	Wanted       bool            `json:"wanted"`
	// Tool is the environment tool the live process runs under, such as
	// direnv or mise ("custom" for a configured wrap).
	Tool string `json:"tool,omitempty"`

	// Temporary marks a copy of the configured server Origin that runs in
	// the checkout at Worktree; it is not in the config file.
	Temporary bool   `json:"temporary,omitempty"`
	Origin    string `json:"origin,omitempty"`
	Worktree  string `json:"worktree,omitempty"`

	// ForwardedFrom names the connected computer whose server answers on
	// this stopped server's port, forwarded here.
	ForwardedFrom string `json:"forwardedFrom,omitempty"`

	// Exposure is where the running server's listeners can be reached from
	// (loopback, tailnet or network); absent until read. NetworkWarning
	// marks one reachable from the network whose config does not set
	// `lan = true`, which LAN reports. Kind names the tool the command
	// starts (see discover.CommandKind) while NetworkWarning is set, for the
	// dashboard's fix.
	Exposure       ports.Exposure `json:"exposure,omitempty"`
	NetworkWarning bool           `json:"networkWarning,omitempty"`
	LAN            bool           `json:"lan,omitempty"`
	Kind           string         `json:"kind,omitempty"`

	// stopExpired marks a server whose run is still there after its stop's
	// deadline: a Stop stops it again and no start launches next to it.
	stopExpired bool
	// sent are the rules the daemon sent with a decoded view, which its
	// methods answer with; nil for a view of this daemon's own.
	sent *viewRules
}

// Health is whether a server should run and whether it is ready (running
// and still answering), the rule behind monitoring checks. A server should run when it crashed, when it
// exited although its restart policy is always (the policy gave up), and
// while it is wanted (started and not stopped by the user). A task is
// ready once done, and while its process runs unless required (a monitor
// naming it asks whether it is done), not while it waits for its
// dependencies; done, it is not expected to run, so it counts
// only when required, while it runs or is due to run again, and when it
// failed.
// Reason explains a server that should run and is not ready: its note,
// else its status.
type Health struct {
	Expected bool
	Ready    bool
	Reason   string
}

// Degraded reports a server that should run and is not ready.
func (h Health) Degraded() bool { return h.Expected && !h.Ready }

// Health classifies the server for monitoring; a required server should
// run whatever its state, also after a stop.
func (v View) Health(required bool) Health {
	h := Health{
		Expected: required || v.Wanted || v.Status == Crashed || (v.Status == Exited && v.Restart == config.RestartAlways),
		Ready:    v.Status == Running && !v.Unready,
	}
	if v.Oneshot {
		h.Ready = v.Done || (v.Status == Starting && v.PID != 0 && !required)
	}
	if h.Degraded() {
		h.Reason = v.Note
		if h.Reason == "" {
			h.Reason = string(v.Status)
		}
	}
	return h
}

// Display is the state a client shows for a server: its status, or one of
// the three states the status alone does not tell.
type Display string

const (
	DisplayExternal Display = "external" // stopped, while another process holds its port
	DisplayUnready  Display = "unready"  // running, but stopped answering
	DisplayDone     Display = "done"     // a task that exited with code 0
)

// Display is the state to show for the server.
func (v View) Display() Display {
	if v.sent != nil {
		return v.sent.Display
	}
	switch {
	case v.Status == Stopped && v.External != nil:
		return DisplayExternal
	case v.Status == Running && v.Unready:
		return DisplayUnready
	case v.Status == Exited && v.Done:
		return DisplayDone
	}
	return Display(v.Status)
}

// HasProcess reports whether the server has a process: it runs, stops, or
// starts with its process launched. A start waiting for its dependencies,
// for the previous process group to end or in its preflight has none yet
// (the starting phase), and neither has a task waiting for its run.
func (v View) HasProcess() bool {
	if v.sent != nil {
		return v.sent.HasProcess
	}
	switch v.Status {
	case Running, Stopping:
		return true
	case Starting:
		return v.PID != 0
	case Stopped, Crashed, Exited, Blocked:
	}
	return false
}

// IsUp reports whether the server's process runs and is not shutting down:
// its address opens and its terminal takes input.
func (v View) IsUp() bool {
	if v.sent != nil {
		return v.sent.IsUp
	}
	return v.HasProcess() && v.Status != Stopping
}

// CanStart reports whether a start has something to do: no process runs,
// no start is under way and no run of the server outlived its stop's
// deadline. A start of a starting server, with or without its process,
// joins the start under way; a stopping server is not offered a start
// while it stops.
func (v View) CanStart() bool {
	if v.sent != nil {
		return v.sent.CanStart
	}
	if v.stopExpired {
		return false
	}
	switch v.Status {
	case Running, Starting, Stopping:
		return false
	case Stopped, Crashed, Exited, Blocked:
	}
	return true
}

// CanStop reports whether a stop has something to do: a process runs that
// is not already stopping, a start is under way, a start is to follow,
// which the stop cancels (an automatic restart is due, or a stopping
// server starts again once it exits: StartFollows), or a run of the
// server outlived its stop's deadline, which the stop stops again.
func (v View) CanStop() bool {
	if v.sent != nil {
		return v.sent.CanStop
	}
	if v.stopExpired {
		return true
	}
	switch v.Status {
	case Running, Starting:
		return true
	case Stopping:
		return v.StartFollows
	case Stopped, Crashed, Exited, Blocked:
	}
	return v.RestartPending
}

// CanRestart reports whether a restart has something to do: as CanStop,
// except for a stopping server, which a restart under way already starts
// again or a Stop has ended.
func (v View) CanRestart() bool {
	if v.sent != nil {
		return v.sent.CanRestart
	}
	return v.CanStop() && v.Status != Stopping
}

// HeldWhileRetrying reports whether another process holds the port of a
// server waiting for its automatic restart: taking the port over
// is what starts it, since a plain start fails while the port is in use.
func (v View) HeldWhileRetrying() bool {
	if v.sent != nil {
		return v.sent.HeldWhileRetrying
	}
	return v.RestartPending && v.External != nil && !v.HasProcess()
}

// GroupTargets returns the members of a group that a group action applies
// to, in their order: "start" takes the enabled members CanStart reports
// for, "stop" the members CanStop and "restart" those CanRestart reports
// for. Other verbs take none. The daemon picks a bulk request's group
// targets with it (Supervisor.GroupTargets) and sends how many each action
// takes (GroupActions), so clients never pick them.
func GroupTargets(members []View, verb string) []View {
	var out []View
	for _, v := range members {
		var ok bool
		switch verb {
		case "start":
			ok = v.Enabled && v.CanStart()
		case "stop":
			ok = v.CanStop()
		case "restart":
			ok = v.CanRestart()
		}
		if ok {
			out = append(out, v)
		}
	}
	return out
}

// GroupActions is how many members of a group each group action applies to
// (GroupTargets); a client offers an action while its count is above 0.
type GroupActions struct {
	Start   int `json:"start"`
	Stop    int `json:"stop"`
	Restart int `json:"restart"`
}

// GroupActionsOf returns the GroupActions of every group the views hold,
// by name; "" is the servers without a group.
func GroupActionsOf(views []View) map[string]GroupActions {
	out := map[string]GroupActions{}
	for _, g := range groupsOf(views) {
		members := membersOf(views, g)
		out[g] = GroupActions{
			Start:   len(GroupTargets(members, "start")),
			Stop:    len(GroupTargets(members, "stop")),
			Restart: len(GroupTargets(members, "restart")),
		}
	}
	return out
}

// GroupTargets returns the names of the servers a group action with verb
// applies to in each of groups ("" is the servers without a group), as
// GroupTargets picks them from the current state, in that state's order.
// A group no server is in is an error.
func (s *Supervisor) GroupTargets(groups []string, verb string) ([]string, error) {
	views := s.Snapshot(0)
	known := groupsOf(views)
	picked := map[string]bool{}
	for _, g := range groups {
		if !slices.Contains(known, g) {
			if g == "" {
				return nil, errors.New("no server is outside a group")
			}
			return nil, fmt.Errorf("unknown group %q", g)
		}
		for _, v := range GroupTargets(membersOf(views, g), verb) {
			picked[v.Name] = true
		}
	}
	var out []string
	for _, v := range views {
		if picked[v.Name] {
			out = append(out, v.Name)
		}
	}
	return out, nil
}

// groupsOf returns the groups the views are in, in order of appearance.
func groupsOf(views []View) []string {
	var out []string
	for _, v := range views {
		if !slices.Contains(out, v.Group) {
			out = append(out, v.Group)
		}
	}
	return out
}

// membersOf returns the views in group.
func membersOf(views []View, group string) []View {
	var out []View
	for _, v := range views {
		if v.Group == group {
			out = append(out, v)
		}
	}
	return out
}

// viewRules are the answers of View's rules, sent with each view so that
// clients read them instead of deriving them again.
type viewRules struct {
	Display           Display `json:"display"`
	HasProcess        bool    `json:"hasProcess"`
	IsUp              bool    `json:"isUp"`
	CanStart          bool    `json:"canStart"`
	CanStop           bool    `json:"canStop"`
	CanRestart        bool    `json:"canRestart"`
	HeldWhileRetrying bool    `json:"heldWhileRetrying"`
}

// MarshalJSON encodes v with the answers of its rules (viewRules), so they
// always agree with the fields they follow from; a decoded view keeps the
// ones the daemon sent.
func (v View) MarshalJSON() ([]byte, error) {
	type fields View // without MarshalJSON, so encoding it does not recurse
	return json.Marshal(struct {
		fields
		viewRules
	}{fields(v), viewRules{
		Display:           v.Display(),
		HasProcess:        v.HasProcess(),
		IsUp:              v.IsUp(),
		CanStart:          v.CanStart(),
		CanStop:           v.CanStop(),
		CanRestart:        v.CanRestart(),
		HeldWhileRetrying: v.HeldWhileRetrying(),
	}})
}

// UnmarshalJSON decodes a view with the rules the daemon sent, which its
// methods then answer with, so a client of another version than the daemon
// shows what the daemon decides. Every daemon a client reads sends them
// (server.MinAPI); one that does not is refused before its views are used.
func (v *View) UnmarshalJSON(data []byte) error {
	type fields View // without UnmarshalJSON, so decoding it does not recurse
	if err := json.Unmarshal(data, (*fields)(v)); err != nil {
		return err
	}
	var sent viewRules
	if err := json.Unmarshal(data, &sent); err != nil {
		return err
	}
	v.sent = &sent
	return nil
}

// Snapshot returns all servers in configuration order, each followed by
// its temporary copies, then the removed servers whose runs still end.
// daemonPort is used to build *.localhost alias URLs served by the
// daemon's proxy.
func (s *Supervisor) Snapshot(daemonPort int) []View {
	type icon struct{ dir, explicit string }
	s.mu.Lock()
	base, volatile := s.env.Cached(s.appliedLocked().OwnEnv)
	out := make([]View, 0, len(s.snap.Views))
	icons := make([]icon, 0, len(s.snap.Views))
	for _, lv := range s.snap.Views {
		r := s.recs[lv.Name]
		if lv.Dropped {
			// A removed server is shown from the run it still ends.
			m := s.metaLocked(lv.Run)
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
		out = append(out, s.viewLocked(r, lv, daemonPort, base, volatile))
		icons = append(icons, icon{r.cfg.Dir, r.cfg.Icon})
	}
	s.mu.Unlock()
	// The icon lookup reads the file system, so it runs without the lock.
	for i, ic := range icons {
		out[i].HasIcon = IconPath(ic.dir, ic.explicit) != ""
	}
	return out
}

// viewStatus is the status clients see for the loop's view v whose run
// is info: a run whose child runs is starting until it is ready, and a
// task is never running, but starting while it runs.
func viewStatus(v loop.View, info runInfo, task bool) Status {
	if v.Status == loop.Running && (task || !info.Ready && !v.Ready) {
		return Starting
	}
	return Status(v.Status)
}

// viewLocked is the public view of record r, whose loop view is lv.
func (s *Supervisor) viewLocked(r *rec, lv loop.View, daemonPort int, base []string, volatile map[string]bool) View {
	c := r.cfg
	info, live := s.snap.Runs[lv.Run]
	live = live && (info.Phase == loop.Live || info.Phase == loop.Spawning)
	meta := s.metaLocked(lv.Run)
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
	unready := status == Running && lost && !r.missingSince.IsZero() && time.Since(r.missingSince) >= listenerLossDelay
	v := View{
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
		StartFollows:   lv.Status == loop.Stopping && (lv.Starting || lv.Wanted),
		stopExpired:    live && info.Expired,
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
		left := max(time.Until(r.restartAt), 0)
		if left > time.Second {
			left = left.Round(time.Second)
		}
		v.Note += fmt.Sprintf("%s %d of %d in %s", restartingNote, max(lv.Retries, 1), loop.MaxRetries, left)
	}
	if live && info.Running {
		v.PID = info.PGID
	}
	if live && meta != nil {
		v.Tool = meta.Tool
		v.Stale = status != Stopping && !lv.Dropped && r.stale(meta, s.appliedLocked(), base, volatile)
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

// iconCandidates are common locations of a project's favicon or logo.
var iconCandidates = []string{
	"public/favicon.svg", "public/icon.svg", "public/logo.svg",
	"public/favicon.png", "public/icon.png", "public/apple-touch-icon.png",
	"public/favicon.ico",
	"public/icons/favicon.svg", "public/icons/favicon-32.png", "public/icons/icon-192.png",
	"app/icon.svg", "app/icon.png", "app/favicon.ico",
	"src/app/icon.svg", "src/app/icon.png", "src/app/favicon.ico",
	"static/favicon.svg", "static/favicon.png", "static/favicon.ico",
	"src/assets/logo.svg", "src/assets/images/logo.png",
	"apps/web/public/favicon.svg", "apps/web/public/favicon.ico",
	"apps/web/src/app/icon.svg", "apps/web/app/favicon.ico",
	"web/public/favicon.svg", "web/public/favicon.ico",
	"frontend/public/favicon.svg", "frontend/public/favicon.ico",
}

type iconEntry struct {
	path string
	at   time.Time
}

var iconCache sync.Map // dir+"\x00"+explicit -> iconEntry

// IconPath returns the icon file for a server directory, preferring an
// explicitly configured one. Results are cached for a minute.
func IconPath(dir, explicit string) string {
	key := dir + "\x00" + explicit
	if e, ok := iconCache.Load(key); ok && time.Since(e.(iconEntry).at) < time.Minute {
		return e.(iconEntry).path
	}
	p := findIcon(dir, explicit)
	iconCache.Store(key, iconEntry{p, time.Now()})
	return p
}

func findIcon(dir, explicit string) string {
	if explicit != "" {
		if st, err := os.Stat(explicit); err == nil && !st.IsDir() {
			return explicit
		}
		return ""
	}
	for _, rel := range iconCandidates {
		p := filepath.Join(dir, rel)
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Size() < 2<<20 {
			return p
		}
	}
	return ""
}
