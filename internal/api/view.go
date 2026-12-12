package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/ports"
)

// Status is the lifecycle state of a server.
type Status string

const (
	Stopped  Status = "stopped"  // not running
	Starting Status = "starting" // process alive, not yet accepting connections
	Running  Status = "running"  // process alive and ready
	Stopping Status = "stopping" // stop requested, waiting for exit
	Crashed  Status = "crashed"  // exited with an error
	Exited   Status = "exited"   // exited cleanly on its own
	Blocked  Status = "blocked"  // could not start: port taken by another process
)

// View is the public, JSON-serialisable state of one server. The daemon
// builds it (supervisor.Supervisor.Snapshot); its methods are the rules
// for what a client shows and offers, sent with every view.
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

	// StopExpired marks a server whose run is still there after its stop's
	// deadline: a Stop stops it again and no start launches next to it.
	// It is not sent: clients read the rules that follow from it.
	StopExpired bool `json:"-"`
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
	if v.StopExpired {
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
	if v.StopExpired {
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

// CanRestart reports whether the daemon takes a restart of a running
// server: one that is not starting, stopping, outliving its stop's deadline
// or waiting for its automatic restart, which the daemon answers busy.
func (v View) CanRestart() bool {
	if v.sent != nil {
		return v.sent.CanRestart
	}
	return v.Status == Running && !v.StopExpired && !v.RestartPending
}

// HeldWhileRetrying reports whether another process holds the port of a
// server waiting for its automatic restart: ending that process (the
// port's kill action) lets it start, since a start fails while the port is
// in use.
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

// GroupTargetNames returns the names of the servers a group action with
// verb applies to in each of groups ("" is the servers without a group),
// as GroupTargets picks them from views, in their order.
// A group no server is in is an error.
func GroupTargetNames(views []View, groups []string, verb string) ([]string, error) {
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
// (MinAPI); one that does not is refused before its views are used.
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
