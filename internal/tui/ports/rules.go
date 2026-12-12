// Package ports is the terminal UI's ports pane (design/tui.md "Ports"):
// the processes listening on TCP ports as the daemon reports them
// (GET /api/listeners), what each is in the daemon's terms, and freeing a
// port through the daemon's kill action, also for the server it blocks.
package ports

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/padmk/portside/internal/client"
	"github.com/padmk/portside/internal/ports"
	"github.com/padmk/portside/internal/server"
	"github.com/padmk/portside/internal/supervisor"
	"github.com/padmk/portside/internal/tui/ui"
)

// Listener is one listening process with what the daemon knows of it.
type Listener = server.ListenerView

// Item names a listener.
func Item(l Listener) ui.Selection { return ui.PortItem(l.PID, l.Port) }

// Role is what a port is in the daemon's terms.
type Role int

const (
	RoleOther     Role = iota
	RoleManaged        // a managed server's own process
	RoleContainer      // a container's published port
	RoleBlocks         // a configured server's port, held by another process
)

// RoleOf is a listener's role; RoleManaged needs a server and a process the
// daemon started (not the daemon itself, which is protected).
func RoleOf(l Listener) Role {
	switch {
	case l.Container != nil:
		return RoleContainer
	case l.Managed && l.Server != "" && l.Via == "" && l.Protected == "":
		return RoleManaged
	case l.Server != "" && !l.Managed:
		return RoleBlocks
	}
	return RoleOther
}

// Describe says what the port is: "server web", "container db (shop)",
// "blocks web", or the protection's reason for the daemon itself.
func Describe(l Listener) string {
	switch RoleOf(l) {
	case RoleManaged:
		return "server " + l.Server
	case RoleContainer:
		c := l.Container
		name := c.Name
		if c.Service != "" {
			name = c.Service
		}
		if c.Server != "" {
			return "container " + name + " (" + c.Server + ")"
		}
		return "container " + name
	case RoleBlocks:
		return "blocks " + l.Server
	case RoleOther:
	}
	if l.Managed && l.Server != "" {
		return l.Server
	}
	return "unmanaged"
}

// Reach is where the listener can be reached from: this computer only
// (loopback), all interfaces, or the addresses it binds.
func Reach(l Listener) string {
	local := len(l.Addresses) > 0
	for _, a := range l.Addresses {
		switch a {
		case "*", "0.0.0.0", "[::]", "::":
			return "all interfaces"
		}
		if !loopback(a) {
			local = false
		}
	}
	if local {
		return "local"
	}
	return strings.Join(l.Addresses, " ")
}

func loopback(a string) bool {
	a = strings.Trim(a, "[]")
	return a == "::1" || a == "localhost" || strings.HasPrefix(a, "127.")
}

// findServer finds a server by name in the snapshot.
func findServer(env *ui.Env, name string) (supervisor.View, bool) {
	if env.State != nil {
		for _, v := range env.State.Servers {
			if v.Name == name {
				return v, true
			}
		}
	}
	return supervisor.View{}, false
}

// URL is the port's address as it opens from here: on this computer
// http://127.0.0.1:<port>; on another computer its forwarded port, or the
// proxy of the server whose configured port it is (ui.Session.PortURL),
// else "".
func URL(env *ui.Env, l Listener) string {
	if !env.Session.Remote() {
		return "http://127.0.0.1:" + strconv.Itoa(l.Port)
	}
	serverPort := 0
	if v, ok := findServer(env, l.Server); ok {
		serverPort = v.Port
	}
	return env.Session.PortURL(l.Server, serverPort, l.Port)
}

// Off is why action id does nothing on listener l, "" when it acts. Kill
// on a managed server's port stops the server instead (KillStops).
func Off(env *ui.Env, id string, l Listener) string {
	switch id {
	case "kill":
		if RoleOf(l) == RoleManaged {
			if v, ok := findServer(env, l.Server); !ok || !v.CanStop() {
				return l.Server + " is not running"
			}
			return ""
		}
		if l.Protected != "" {
			return "protected: " + l.Protected
		}
	case "stop-and-start":
		if RoleOf(l) != RoleBlocks {
			return "no configured server waits for this port"
		}
		return StopAndStartOff(env, l.Server)
	case "open", "copy-url":
		if URL(env, l) == "" {
			return env.Session.NoAddress(l.Port)
		}
	case "open-detail":
		switch RoleOf(l) {
		case RoleOther:
			return "no server or container of the daemon's uses this port"
		case RoleManaged, RoleContainer, RoleBlocks:
		}
	default:
		return "not for a port"
	}
	return ""
}

// StopAndStartOff is why a server cannot start after stopping the process
// on its port: only a server whose port the daemon reports held by a known
// process can, shown as waiting for it or blocked by a start that found it
// taken, as the dashboard's port banner offers it.
func StopAndStartOff(env *ui.Env, name string) string {
	v, ok := findServer(env, name)
	switch {
	case !ok:
		return "no server named " + name
	case v.External == nil || v.HasProcess():
		return "its port is not held by another process"
	case v.External.PID == 0 || v.External.Start == "":
		return fmt.Sprintf("port %d is taken, but the process holding it is not known", v.External.Port)
	}
	return ""
}

// KillStops reports whether kill on l stops a managed server.
func KillStops(l Listener) bool { return RoleOf(l) == RoleManaged }

// ConfirmKill asks before killing the process on a port, naming it, its
// PID and the port; yes runs it.
func ConfirmKill(l Listener, yes tea.Cmd) tea.Cmd {
	return func() tea.Msg {
		return ui.ConfirmMsg{
			Title:   fmt.Sprintf("Kill the process on port %d?", l.Port),
			Body:    fmt.Sprintf("%s (pid %d) is sent SIGTERM. Unsaved work in that process is lost.", l.Command, l.PID),
			Confirm: "Kill",
			Yes:     yes,
		}
	}
}

// ConfirmStopAndStart asks before the daemon stops holder, the process on
// the port server is configured for, and then starts server, naming the
// process, its PID and the port; yes runs it. Cancel is the dialog's
// default.
func ConfirmStopAndStart(server string, holder ports.Listener, yes tea.Cmd) tea.Cmd {
	return func() tea.Msg {
		return ui.ConfirmMsg{
			Title: fmt.Sprintf("Stop the process on port %d and start %s?", holder.Port, server),
			Body: fmt.Sprintf("%s (pid %d) holds port %d, which %s is configured for. It is sent SIGTERM; once the port is free, %s starts. Unsaved work in that process is lost.",
				holder.Command, holder.PID, holder.Port, server, server),
			Confirm: "Stop it and start",
			Yes:     yes,
		}
	}
}

// ConfirmForceKill asks before the daemon sends SIGKILL to holder, which
// outlasted SIGTERM; yes runs it.
func ConfirmForceKill(holder ports.Listener, yes tea.Cmd) tea.Cmd {
	return func() tea.Msg {
		return ui.ConfirmMsg{
			Title:   fmt.Sprintf("Port %d is still busy", holder.Port),
			Body:    fmt.Sprintf("%s (pid %d) did not end after SIGTERM. Force kill sends SIGKILL, which it cannot handle; unsaved work in it is lost.", holder.Command, holder.PID),
			Confirm: "Force kill",
			Yes:     yes,
		}
	}
}

// FreeMsg is a kill action the user confirmed: free the port holder holds,
// with SIGKILL when Force, then start ThenStart unless it is "".
type FreeMsg struct {
	Holder    ports.Listener
	Force     bool
	ThenStart string
}

// FreeDoneMsg is the end of a kill action: Done for the operation, and
// Busy, the process on the port, when it outlasted SIGTERM.
type FreeDoneMsg struct {
	Done ui.OpDoneMsg
	Busy *ports.Listener
	Free FreeMsg
}

// Free asks the daemon to free the port of msg.Holder as operation op on
// items. The daemon checks right before it signals that the same process
// (pid and start time) still holds the port, and never escalates by itself.
func Free(c *client.Client, op int, items []ui.Selection, msg FreeMsg) tea.Cmd {
	return func() tea.Msg {
		// The daemon waits up to 5 seconds for the port, then starts.
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		h := msg.Holder
		label := fmt.Sprintf("stop %s on port %d", h.Command, h.Port)
		if msg.Force {
			label = fmt.Sprintf("force kill %s on port %d", h.Command, h.Port)
		}
		if msg.ThenStart != "" {
			label += " and start " + msg.ThenStart
		}
		body := server.KillRequest{Port: h.Port, PID: h.PID, Start: h.Start, Force: msg.Force, ThenStart: msg.ThenStart}
		err := c.Do(ctx, http.MethodPost, "/api/listeners/kill", body, nil)
		done := FreeDoneMsg{Done: ui.OpDoneMsg{ID: op, Label: label, Items: items, Err: err}, Free: msg}
		if apiErr, ok := errors.AsType[*client.APIError](err); ok && apiErr.Code == string(server.KillBusy) {
			var reply server.KillReply
			if json.Unmarshal(apiErr.Body, &reply) == nil && reply.Holder != nil && reply.Holder.Start != "" {
				done.Busy = reply.Holder
			}
		}
		return done
	}
}

// PaletteActions are the port actions the palette lists for each port;
// stop-and-start is the blocked server's entry.
var PaletteActions = []string{"kill", "open", "copy-url"}

// Label names action id on a port for the palette and the menu: "Kill
// node 5141 on :3016", "Stop server web on :3000" where kill stops a
// managed server.
func Label(id string, l Listener) string {
	port := ":" + strconv.Itoa(l.Port)
	switch id {
	case "kill":
		if KillStops(l) {
			return "Stop server " + l.Server + " on " + port
		}
		return fmt.Sprintf("Kill %s %d on %s", l.Command, l.PID, port)
	case "open":
		return "Open " + port + " in the browser"
	case "copy-url":
		return "Copy the address of " + port
	}
	return id + " " + port
}
