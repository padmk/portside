package keymap

import "cmp"

// pane adds a pane's bindings in display order. A pane action with
// an argument uses the current selection when no argument is given.
// A menu entry doubles as the help text unless it needs a longer one.
func (r *Registry) pane(scope Scope, actions []Action) {
	for i := range actions {
		a := &actions[i]
		a.Scope, a.Group = scope, scope.Title()
		a.Help = cmp.Or(a.Help, a.MenuLabel)
		a.Short = cmp.Or(a.Short, a.ID)
		a.Optional = a.Arg != ArgNone
	}
	r.Add(actions...)
}

func (r *Registry) containerActions() {
	r.pane(ScopeContainers, []Action{
		{ID: "toggle", Keys: []string{"space"}, Help: "Start or stop", Arg: ArgContainer, Footer: true, Short: "start/stop"},
		{ID: "restart", Keys: []string{"r"}, MenuLabel: "Restart", Arg: ArgContainer, Footer: true},
		{ID: "start", Keys: []string{"S"}, MenuLabel: "Start", Arg: ArgContainer},
		{ID: "stop", Keys: []string{"s"}, MenuLabel: "Stop", Arg: ArgContainer},
		{ID: "shell", Keys: []string{"a"}, Help: "Shell in the container", MenuLabel: "Shell", Arg: ArgContainer, Footer: true},
		{ID: "open", Keys: []string{"o"}, Help: "Open the first published port in the browser", MenuLabel: "Open in browser", Arg: ArgContainer, Footer: true},
		{ID: "copy-url", Keys: []string{"y"}, Help: "Copy the first published port's address", MenuLabel: "Copy address", Arg: ArgContainer},
		{ID: "recreate", Help: "Recreate the service", MenuLabel: "Recreate", Arg: ArgContainer},
		{ID: "rebuild", Help: "Rebuild the image and recreate", MenuLabel: "Rebuild and recreate", Arg: ArgContainer},
		{ID: "pull", Help: "Pull the image and recreate", MenuLabel: "Pull and recreate", Arg: ArgContainer},
		{ID: "start-project", Help: "Start the project's containers", MenuLabel: "Start project", Arg: ArgProject},
		{ID: "stop-project", Help: "Stop the project's containers", MenuLabel: "Stop project", Arg: ArgProject},
		{ID: "down-project", Keys: []string{"d"}, Help: "Remove the project's containers (volumes are kept)", MenuLabel: "Remove project", Arg: ArgProject, Short: "down", Destructive: true},
		{ID: "dismiss-job", Help: "Dismiss the finished compose job", MenuLabel: "Dismiss job", Arg: ArgContainer},
		{ID: "open-detail", Keys: []string{"enter"}, Help: "Show logs, or fold a project", Footer: true, Short: "logs"},
	})
}

func (r *Registry) portActions() {
	r.pane(ScopePorts, []Action{
		{ID: "kill", Keys: []string{"d"}, Help: "Kill the process", MenuLabel: "Kill process", Arg: ArgPort, Footer: true, Destructive: true},
		{ID: "free-port", Keys: []string{"t"}, MenuLabel: "Free the port for the server it blocks"},
		{ID: "open", Keys: []string{"o"}, MenuLabel: "Open in browser", Footer: true},
		{ID: "copy-url", Keys: []string{"y"}, Help: "Copy the address", MenuLabel: "Copy address"},
		{ID: "open-detail", Keys: []string{"enter"}, Help: "Select the server or container on this port", Footer: true, Short: "select"},
		{ID: "filter", Keys: []string{"/"}, Help: "Filter", Footer: true},
		{ID: "back", Keys: []string{"esc"}, Help: "Clear the filter, then close the pane", Short: "close"},
	})
}
