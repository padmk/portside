package tui

import (
	"cmp"
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/padmk/portside/internal/api"
	"github.com/padmk/portside/internal/tui/act"
	"github.com/padmk/portside/internal/tui/containers"
	"github.com/padmk/portside/internal/tui/keymap"
	"github.com/padmk/portside/internal/tui/logs"
	"github.com/padmk/portside/internal/tui/overlay"
	"github.com/padmk/portside/internal/tui/ports"
	"github.com/padmk/portside/internal/tui/ui"
	"github.com/padmk/portside/internal/viewfmt"
)

// targetActions are the servers' actions that act on a target (a server or
// a group header). Keys, the menu and the command line all run them
// through act with the target they resolved, so a selection that changes
// in between never redirects them.
var targetActions = map[string]bool{
	"toggle": true, "start": true, "stop": true, "restart": true,
	"start-group": true, "stop-group": true, "restart-group": true,
	"attach": true, "open": true, "copy-url": true, "shell": true,
	"editor": true, "terminal": true, "toggle-enabled": true,
	"clear-logs": true, "delete": true, "edit": true, "free-port": true,
}

// groupVerbs maps an action on a group header to the group's verb.
var groupVerbs = map[string]string{
	"start": "start", "stop": "stop", "restart": "restart",
	"start-group": "start", "stop-group": "stop", "restart-group": "restart",
}

// op is an operation whose request is in progress on an item.
type op struct {
	id   int
	verb string // "restarting"
}

// cursorTarget is what the active list's visible cursor is on
// (followSelection keeps it so); none when the list shows no rows.
func (m *model) cursorTarget() ui.Selection { return m.env.Target }

// members are a group's servers in config order; "" is the ungrouped ones.
func (m *model) members(group string) []api.View {
	var out []api.View
	if m.env.State != nil {
		for _, v := range viewfmt.Ordered(m.env.State) {
			if v.Group == group {
				out = append(out, v)
			}
		}
	}
	return out
}

// groupCount is how many members of group the daemon applies a group verb
// to (api.State.GroupActions); 0 for other verbs.
func (m *model) groupCount(verb, group string) int {
	if m.env.State == nil {
		return 0
	}
	a := m.env.State.GroupActions[group]
	switch verb {
	case "start":
		return a.Start
	case "stop":
		return a.Stop
	case "restart":
		return a.Restart
	}
	return 0
}

// groupVerb is the group verb action id runs on a group header: space
// stops when a member can stop, else starts; false for an action a group
// header does not take.
func (m *model) groupVerb(id, group string) (string, bool) {
	if id != "toggle" {
		verb, ok := groupVerbs[id]
		return verb, ok
	}
	if m.groupCount("stop", group) > 0 {
		return "stop", true
	}
	return "start", true
}

// serverVerb is the verb action id runs on server v: space stops a server
// that can stop, else starts it; any other id is its own verb.
func serverVerb(id string, v api.View) string {
	switch {
	case id != "toggle":
		return id
	case v.CanStop:
		return "stop"
	}
	return "start"
}

// off is why action id does nothing on target t, "" when it acts: one
// rule for keys, menus, the footer, the palette and the command line.
func (m *model) off(id string, t ui.Selection) string {
	if why, ok := m.itemOff(id, t); ok {
		return why
	}
	switch t.Kind {
	case ui.SelectGroup:
		verb, ok := m.groupVerb(id, t.Name)
		if !ok {
			return "needs a server, not a group header"
		}
		return m.groupOff(verb, t.Name)
	case ui.SelectServer:
	default:
		return "nothing selected"
	}
	v, ok := m.env.Server(t.Name)
	if !ok {
		return "no server named " + t.Name
	}
	verb := serverVerb(id, v)
	switch verb {
	case "start", "stop", "restart", "toggle-enabled", "delete":
		if o, busy := m.inProgress(verb, t); busy {
			return "already " + o.verb
		}
	}
	switch verb {
	case "start":
		if !v.CanStart {
			return "already " + string(v.Display())
		}
	case "stop":
		if !v.CanStop {
			return "not running"
		}
	case "restart":
		switch {
		case v.CanRestart:
		case v.CanStart && v.RestartPending:
			return "waiting for an automatic restart. Press S to start now"
		case v.CanStart && !v.Enabled:
			return "disabled; S starts it anyway"
		case v.CanStart:
		case v.Status == api.Starting || v.Status == api.Stopping:
			return "already " + string(v.Display())
		default:
			return "busy, try again in a moment"
		}
	case "attach":
		if !v.HasProcess() {
			return "not running"
		}
	case "open", "copy-url":
		if m.env.Session.URL(v.Name, v.URL) == "" {
			return "no URL"
		}
	case "shell", "editor", "terminal":
		if m.env.Session.Remote() {
			return "only on this computer"
		}
	case "start-group", "stop-group", "restart-group":
		if v.Group == "" {
			return "not in a group"
		}
		return m.groupOff(groupVerbs[id], v.Group)
	case "delete":
		if v.Temporary {
			return "a temporary copy, not in the config; stop it to remove it"
		}
	case "edit":
		if v.Temporary {
			return "a temporary copy, not in the config"
		}
	case "free-port":
		return ports.FreePortOff(&m.env, v.Name)
	}
	return ""
}

// groupOff is why a group verb does nothing on a group: no member it
// applies to (groupCount).
func (m *model) groupOff(verb, group string) string {
	if m.groupCount(verb, group) > 0 {
		return ""
	}
	return map[string]string{"start": "nothing to start", "stop": "nothing running", "restart": "nothing running to restart"}[verb]
}

// act runs a target action on t, or says why it does nothing there.
func (m *model) act(id string, t ui.Selection) tea.Cmd {
	if why := m.off(id, t); why != "" {
		subject := t.Name
		if t.Kind == ui.SelectGroup {
			subject = ui.GroupLabel(t.Name)
		}
		if subject == "" || t.Kind == ui.SelectNone {
			return m.warn(id + ": " + why)
		}
		return m.warn(id + " " + subject + ": " + why)
	}
	if cmd, ok := m.itemAct(id, t); ok {
		return cmd
	}
	if t.Kind == ui.SelectGroup {
		verb, _ := m.groupVerb(id, t.Name)
		return m.groupOp(verb, t.Name)
	}
	v, _ := m.env.Server(t.Name)
	switch id {
	case "toggle", "start", "stop", "restart":
		return m.serverOp(serverVerb(id, v), v.Name)
	case "start-group", "stop-group", "restart-group":
		return m.groupOp(groupVerbs[id], v.Group)
	case "attach":
		return logs.AttachContext(m.env.Context, &m.env, v.Name)
	case "open":
		return act.Open(v.Name, m.env.Session.URL(v.Name, v.URL))
	case "copy-url":
		return act.Copy(m.env.Session.URL(v.Name, v.URL))
	case "shell":
		return act.Shell(&m.env, v)
	case "editor", "terminal":
		return act.OpenOnDesktop(&m.env, v.Name, id)
	case "toggle-enabled":
		return act.SetEnabled(&m.env, v.Name, !v.Enabled)
	case "clear-logs":
		return act.ConfirmClearLogs(&m.env, v.Name)
	case "delete":
		return act.ConfirmDelete(&m.env, v)
	case "edit":
		return m.edit.EditServer(&m.env, v.Name)
	case "free-port":
		return m.freeServerPort(v.Name)
	}
	return nil
}

// inProgress returns the operation on item that holds up a server's verb:
// for a stop only a stop under way, so a Stop the daemon offers also
// cancels a start or restart still in progress; for any other verb (also
// one on a container or a port), any operation.
func (m *model) inProgress(verb string, item ui.Selection) (op, bool) {
	if o, ok := m.stops[item]; ok {
		return o, true
	}
	if verb == "stop" {
		return op{}, false
	}
	o, ok := m.ops[item]
	return o, ok
}

// busy is the notice for an item whose operation is still in progress.
func (m *model) busy(items []ui.Selection) tea.Cmd { return m.busyFor("", items) }

// busyFor is busy for a server's verb, which a stop in progress holds up
// and, unless verb is a stop, any other operation (inProgress).
func (m *model) busyFor(verb string, items []ui.Selection) tea.Cmd {
	for _, it := range items {
		if o, ok := m.inProgress(verb, it); ok {
			name := it.Name
			if it.Kind == ui.SelectGroup {
				name = ui.GroupLabel(it.Name)
			}
			return m.warn(name + " is already " + o.verb)
		}
	}
	return nil
}

// begin records an operation on items and returns its id; a stop is
// tracked apart from the others (inProgress).
func (m *model) begin(verb string, items []ui.Selection) int {
	m.opSeq++
	current := op{id: m.opSeq, verb: ui.Progressive(verb)}
	for _, it := range items {
		if verb == "stop" && (it.Kind == ui.SelectServer || it.Kind == ui.SelectGroup) {
			m.stops[it] = current
		} else {
			m.ops[it] = current
		}
		m.env.Pending[it] = current.verb
	}
	return m.opSeq
}

// serverOp starts, stops or restarts one server unless an operation on it
// that holds up verb is in progress.
func (m *model) serverOp(verb, name string) tea.Cmd {
	items := []ui.Selection{ui.ServerItem(name)}
	if cmd := m.busyFor(verb, items); cmd != nil {
		return cmd
	}
	id := m.begin(verb, items)
	return tea.Batch(act.Server(m.env.Client, id, verb, name), m.spin())
}

// groupOp asks the daemon to run a group verb on the group, which applies
// it to the members it picks (act checked groupOff first). The operation
// is the group header's, so the same group verb is not sent twice while
// one is in progress.
func (m *model) groupOp(verb, group string) tea.Cmd {
	items := []ui.Selection{ui.GroupItem(group)}
	if cmd := m.busyFor(verb, items); cmd != nil {
		return cmd
	}
	id := m.begin(verb, items)
	return tea.Batch(act.Group(m.env.Client, id, verb, group), m.spin())
}

// finish ends an operation: only items still marked with its id are
// cleared, so a later operation's mark stays, and an item keeps showing
// the stop or other operation still in progress on it.
func (m *model) finish(msg ui.OpDoneMsg) tea.Cmd {
	for _, it := range msg.Items {
		for _, ops := range []map[ui.Selection]op{m.ops, m.stops} {
			if o, ok := ops[it]; ok && o.id == msg.ID {
				delete(ops, it)
			}
		}
		if o, ok := m.inProgress("", it); ok {
			m.env.Pending[it] = o.verb
		} else {
			delete(m.env.Pending, it)
		}
	}
	switch {
	case msg.Err != nil:
		return m.fail(msg.Label + ": " + msg.Err.Error())
	case len(msg.Errs) == 1:
		return m.fail(msg.Errs[0])
	case len(msg.Errs) > 1:
		for _, e := range msg.Errs {
			m.remember(ui.NoticeMsg{Text: e, Level: ui.LevelError})
		}
		return m.flash(ui.NoticeMsg{Text: fmt.Sprintf("%s: %d failed; :messages lists them", msg.Label, len(msg.Errs)), Level: ui.LevelError}, noticeTime)
	}
	return nil
}

// warn shows a warning notice.
func (m *model) warn(text string) tea.Cmd {
	return m.show(ui.NoticeMsg{Text: text, Level: ui.LevelWarn}, noticeTime)
}

// groupLabel is a group action's label with how many members it applies
// to, "Restart group (2)", and with named the group's name too, "Restart
// group shop (2)".
func (m *model) groupLabel(verb, group string, named bool) string {
	what := "group"
	if named {
		what += " " + groupName(group)
	}
	return fmt.Sprintf("%s %s (%d)", capitalize(verb), what, m.groupCount(verb, group))
}

// groupName is how labels name a group: "(ungrouped)" for "".
func groupName(group string) string { return cmp.Or(group, "(ungrouped)") }

func capitalize(s string) string { return strings.ToUpper(s[:1]) + s[1:] }

// targetTitle names a menu's target: "web", "group shop (3)".
func (m *model) targetTitle(t ui.Selection) string {
	switch t.Kind {
	case ui.SelectGroup:
		return fmt.Sprintf("group %s (%d)", groupName(t.Name), len(m.members(t.Name)))
	case ui.SelectServer:
		return t.Name
	default:
	}
	return ""
}

// serverMenu is the servers' menu for a target, titled with it: the
// group's actions with their counts on a header, else the server's
// actions, with the group ones only when it is in a group, each marked
// with why it is off.
func (m *model) serverMenu(t ui.Selection) overlay.Menu {
	menu := overlay.MenuFor(m.env.Keys, keymap.ScopeServers, m.ascii())
	out := overlay.Menu{Title: m.targetTitle(t)}
	if t.Kind == ui.SelectGroup {
		for _, it := range menu.Items {
			switch it.ActionID {
			case "start", "stop", "restart":
				it.Label = m.groupLabel(it.ActionID, t.Name, false)
				it.Off = m.off(it.ActionID, t)
				out.Items = append(out.Items, it)
			}
		}
		return out
	}
	if t.Kind != ui.SelectServer {
		return out
	}
	v, _ := m.env.Server(t.Name)
	for _, it := range menu.Items {
		if verb, ok := groupVerbs[it.ActionID]; ok && strings.HasSuffix(it.ActionID, "-group") {
			if v.Group == "" {
				continue
			}
			it.Label = m.groupLabel(verb, v.Group, false)
		}
		switch it.ActionID {
		case "toggle":
			it.Label = capitalize(serverVerb("toggle", v))
		case "toggle-enabled":
			it.Label = "Disable"
			if !v.Enabled {
				it.Label = "Enable"
			}
		}
		it.Off = m.off(it.ActionID, t)
		out.Items = append(out.Items, it)
	}
	return out
}

// shownActions are the server actions the Details, Env and Metrics tabs'
// menu offers for the shown server; their keys belong to the list, so the
// menu shows their commands.
var shownActions = []string{"toggle", "restart", "attach", "open", "copy-url", "shell", "editor"}

// shownServerMenu is the menu of the Details, Env and Metrics tabs: the
// shown server's main actions.
func (m *model) shownServerMenu() overlay.Menu {
	t := m.env.Selected
	if t.Kind != ui.SelectServer || !m.hasServer(t.Name) {
		return overlay.Menu{}
	}
	full := m.serverMenu(t)
	out := overlay.Menu{Title: full.Title}
	for _, id := range shownActions {
		for _, it := range full.Items {
			if it.ActionID == id {
				it.Key = ":" + id
				out.Items = append(out.Items, it)
			}
		}
	}
	return out
}

// hintShort is a footer hint's word: space says whether it starts or
// stops the server, enter what it opens, and on a group header the server
// verbs name the group and how many members they apply to.
func (m *model) hintShort(a keymap.Action) string {
	t := m.cursorTarget()
	if a.ID == "open-detail" {
		switch t.Kind {
		case ui.SelectGroup, ui.SelectProject:
			return "fold/unfold"
		case ui.SelectPort:
			if l, ok := m.listener(t); ok {
				return "select " + ports.Describe(l)
			}
		case ui.SelectNone, ui.SelectServer, ui.SelectContainer:
		}
	}
	if a.Scope == keymap.ScopeLogs && a.ID == "attach" && m.env.Selected.Kind == ui.SelectContainer {
		return "shell"
	}
	if a.Scope == keymap.ScopeContainers && a.ID == "toggle" && m.env.State != nil {
		switch t.Kind {
		case ui.SelectContainer:
			if c, ok := containers.Find(m.env.State, t); ok {
				return containers.ToggleVerb(c)
			}
		case ui.SelectProject:
			if p, ok := containers.FindProject(m.env.State, t.Name); ok {
				return strings.ReplaceAll(containers.ProjectToggleVerb(p), "-", " ")
			}
		default:
		}
	}
	if a.Scope == keymap.ScopeServers && a.ID == "toggle" && t.Kind == ui.SelectServer {
		v, _ := m.env.Server(t.Name)
		return serverVerb("toggle", v)
	}
	if a.Scope != keymap.ScopeServers || t.Kind != ui.SelectGroup || strings.HasSuffix(a.ID, "-group") {
		return a.Short
	}
	if verb, ok := m.groupVerb(a.ID, t.Name); ok {
		return strings.ToLower(m.groupLabel(verb, t.Name, false))
	}
	return a.Short
}

// hintOff is why the footer leaves action a out: the rule the menus mark
// it off with (off, logsOff) for the cursor's target, or the shown
// source on the Logs tab. Actions on the pane itself (filter, search,
// enter on a server) have no such rule and always show.
func (m *model) hintOff(a keymap.Action) string {
	t := m.cursorTarget()
	switch a.Scope {
	case keymap.ScopeServers:
		if targetActions[a.ID] {
			return m.off(a.ID, t)
		}
	case keymap.ScopeContainers:
		if a.MenuLabel != "" || a.ID == "toggle" {
			return m.off(a.ID, t)
		}
	case keymap.ScopePorts:
		if a.MenuLabel != "" || a.ID == "open-detail" {
			return m.off(a.ID, t)
		}
	case keymap.ScopeLogs:
		return m.logsOff(a.ID)
	case keymap.ScopeGlobal, keymap.ScopeDetail:
	}
	return ""
}

// logsOff is why a Logs tab action does nothing on the source it shows:
// attach opens a container's shell (containers.Off's rule for shell) or a
// server's terminal (off), and only a server has a scrollback to clear.
func (m *model) logsOff(id string) string {
	sel := m.env.Selected
	switch id {
	case "attach":
		if sel.Kind == ui.SelectContainer {
			return containers.Off(&m.env, "shell", sel)
		}
		return m.off("attach", sel)
	case "clear-logs":
		if sel.Kind == ui.SelectContainer {
			return "the container engine keeps its logs"
		}
		return m.off("clear-logs", sel)
	}
	return ""
}
