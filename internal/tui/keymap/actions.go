package keymap

import "strings"

// Default is the action table. The keys follow lazygit and lazydocker
// (docs/tui.md "Keys"): h and l or the arrows move between panes, [ and ]
// between tabs, J and K scroll the main panel from anywhere, x opens the
// focused pane's menu, ? lists the keys, : runs a command and ctrl+p finds
// an action or a server in the palette.
func Default() *Registry {
	r := &Registry{}
	// keys are the action's keys separated by spaces.
	add := func(scope Scope, group, id, keys, help string) *Action {
		a := Action{Scope: scope, ID: id, Help: help, Short: id, Group: group}
		a.Keys = strings.Fields(keys)
		r.Add(a)
		return &r.actions[len(r.actions)-1]
	}

	// Pane scopes come first: the footer lists the focused pane's hints
	// before the global ones.
	list := func(scope Scope) {
		for _, v := range [][3]string{
			{"down", "j down", "Down"},
			{"up", "k up", "Up"},
			{"next-page", ".", "Next page"},
			{"prev-page", ",", "Previous page"},
			{"top", "< home", "Go to top"},
			{"bottom", "> end", "Go to bottom"},
		} {
			add(scope, "Navigation", v[0], v[1], v[2])
		}
	}

	list(ScopeServers)
	r.pane(ScopeServers, []Action{
		{ID: "toggle", Keys: []string{"space"}, Help: "Start or stop", Arg: ArgServerOrGroup, Footer: true, Short: "start/stop"},
		{ID: "restart", Keys: []string{"r"}, MenuLabel: "Restart", Arg: ArgServerOrGroup, Footer: true},
		{ID: "start", Keys: []string{"S"}, MenuLabel: "Start", Arg: ArgServerOrGroup},
		{ID: "stop", Keys: []string{"s"}, MenuLabel: "Stop", Arg: ArgServerOrGroup},
		{ID: "attach", Keys: []string{"a"}, Help: "Attach to its terminal", MenuLabel: "Attach", Arg: ArgServer, Footer: true},
		{ID: "open", Keys: []string{"o"}, MenuLabel: "Open in browser", Arg: ArgServer, Footer: true},
		{ID: "copy-url", Keys: []string{"y"}, MenuLabel: "Copy URL", Arg: ArgServer},
		{ID: "edit", Keys: []string{"e"}, Help: "Edit its config entry", MenuLabel: "Edit config entry", Arg: ArgServer, Footer: true},
		{ID: "shell", Keys: []string{"E"}, Help: "Shell in its folder", MenuLabel: "Shell in folder", Arg: ArgServer},
		{ID: "editor", Help: "Open folder in editor", MenuLabel: "Open in editor", Arg: ArgServer},
		{ID: "terminal", Help: "Open a terminal app there", MenuLabel: "Open in terminal app", Arg: ArgServer},
		{ID: "start-group", MenuLabel: "Start group", Arg: ArgGroup},
		{ID: "stop-group", MenuLabel: "Stop group", Arg: ArgGroup},
		{ID: "restart-group", MenuLabel: "Restart group", Arg: ArgGroup},
		{ID: "toggle-enabled", MenuLabel: "Enable or disable", Arg: ArgServer},
		{ID: "free-port", MenuLabel: "Free its port", Arg: ArgServer},
		{ID: "clear-logs", Keys: []string{"c"}, Help: "Clear the daemon's scrollback", MenuLabel: "Clear scrollback", Arg: ArgServer, Short: "clear", Destructive: true},
		{ID: "delete", Keys: []string{"d"}, MenuLabel: "Remove from config", Arg: ArgServer, Destructive: true},
		{ID: "open-detail", Keys: []string{"enter"}, Help: "Show logs, or fold a group", Footer: true, Short: "logs"},
		{ID: "collapse-all", Keys: []string{"-"}, Help: "Fold all groups"},
		{ID: "expand-all", Keys: []string{"="}, Help: "Unfold all groups"},
		{ID: "filter", Keys: []string{"/"}, Help: "Filter", Footer: true},
		{ID: "clear-filter", Keys: []string{"esc"}, Help: "Clear filter"},
		{ID: "new", Keys: []string{"n"}, Help: "New server: scan proposals or a form"},
	})

	list(ScopeLogs)
	r.pane(ScopeLogs, []Action{
		{ID: "search", Keys: []string{"/"}, MenuLabel: "Search", Footer: true},
		{ID: "next-match", Keys: []string{"n"}, Help: "Next match"},
		{ID: "prev-match", Keys: []string{"N"}, Help: "Previous match"},
		{ID: "keep-matching", Keys: []string{"F"}, Help: "Only matching lines", MenuLabel: "Only matching"},
		{ID: "follow", Keys: []string{"f"}, Help: "Follow new output", MenuLabel: "Follow", Footer: true},
		{ID: "wrap", Keys: []string{"w"}, MenuLabel: "Wrap lines", Footer: true},
		{ID: "timestamps", Keys: []string{"t"}, MenuLabel: "Time column"},
		{ID: "visual", Keys: []string{"v"}, MenuLabel: "Select lines", Footer: true, Short: "select"},
		{ID: "select-down", Keys: []string{"shift+down"}, Help: "Select down"},
		{ID: "select-up", Keys: []string{"shift+up"}, Help: "Select up"},
		{ID: "yank", Keys: []string{"y"}, MenuLabel: "Copy line"},
		{ID: "scroll-left", Keys: []string{"H"}, Help: "Scroll left"},
		{ID: "scroll-right", Keys: []string{"L"}, Help: "Scroll right"},
		{ID: "attach", Keys: []string{"a"}, Help: "Attach to its terminal", MenuLabel: "Attach", Footer: true},
		{ID: "clear-logs", Keys: []string{"c"}, Help: "Clear the daemon's scrollback", MenuLabel: "Clear scrollback", Short: "clear", Destructive: true},
		{ID: "back", Keys: []string{"esc"}, Help: "Clear the search, then back"},
	})

	list(ScopeDetail)
	r.pane(ScopeDetail, []Action{
		{ID: "copy", Keys: []string{"y"}, Help: "Copy the value under the cursor (:copy on Logs: the line)", Footer: true},
		{ID: "copy-dir", Help: "Copy the directory (:copy-dir from any tab)"},
		{ID: "back", Keys: []string{"esc"}, Help: "Back to the list"},
	})

	list(ScopeContainers)
	r.containerActions()
	list(ScopePorts)
	r.portActions()

	global := func(group, id, keys, help string) *Action { return add(ScopeGlobal, group, id, keys, help) }
	for _, v := range [][3]string{
		{"focus-left", "h left", "Pane on the left"},
		{"focus-right", "l right", "Pane on the right"},
		{"focus-next", "tab", "Next pane"},
		{"focus-prev", "shift+tab", "Previous pane"},
		{"focus-servers", "1", "Servers"},
		{"focus-containers", "2", "Containers (when Docker has some)"},
		{"focus-ports", "3", "Ports (opens the pane)"},
		{"focus-main", "0", "Main panel"},
		{"tab-next", "]", "Next tab"},
		{"tab-prev", "[", "Previous tab"},
		{"screen-next", "+", "Next screen mode (normal, half, full)"},
		{"screen-prev", "_", "Previous screen mode"},
	} {
		global("Panes", v[0], v[1], v[2])
	}
	for _, v := range [][3]string{
		{"scroll-down", "J", "Scroll down"},
		{"scroll-up", "K", "Scroll up"},
		{"half-down", "ctrl+d", "Half page down"},
		{"half-up", "ctrl+u", "Half page up"},
		{"page-down", "pgdown", "Page down"},
		{"page-up", "pgup", "Page up"},
	} {
		global("Main panel", v[0], v[1], v[2])
	}
	menu := global("General", "menu", "x", "Menu of actions")
	menu.Footer = true
	help := global("General", "help", "?", "Keys")
	help.Footer, help.Short = true, "keys"
	global("General", "command", ":", "Command line")
	global("General", "palette", "ctrl+p", "Find an action or a server")
	theme := global("General", "theme", "T", "Next theme")
	theme.Arg, theme.Optional = ArgTheme, true
	icons := global("General", "icons", "", "Next icon set")
	icons.Arg, icons.Optional = ArgIcons, true
	global("General", "reconnect", "R", "Reconnect")
	global("Config", "config", "", "Edit the config in your editor")
	global("Config", "settings", "", "Settings")
	scan := global("Config", "scan", "", "Scan a folder for projects")
	scan.Arg, scan.Optional = ArgText, true
	global("General", "messages", "", "Messages")
	global("General", "ports", "", "Show or hide the listening ports")
	global("General", "start-docker", "", "Start the container engine")
	global("General", "filter-state", "", "Filter by state").Arg = ArgState
	systemActions(global)
	global("General", "quit", "q ctrl+c", "Quit")
	return r
}
