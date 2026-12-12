package cli

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/coder/websocket"

	"github.com/padmk/portside/internal/client"
	"github.com/padmk/portside/internal/docker"
	"github.com/padmk/portside/internal/supervisor"
)

// cmdContainers lists the containers on the active engine and the server
// each belongs to.
func cmdContainers(e *env, args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "start", "stop", "restart", "recreate":
			return cmdContainerAction(e, args[0], args[1:])
		}
	}
	fs := flag.NewFlagSet("containers", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "")
	names, err := parse(fs, args)
	if err != nil {
		return err
	}
	st, err := e.state()
	if err != nil {
		return err
	}
	d := st.Docker
	shown := d.Containers[:0]
	for _, c := range d.Containers {
		if len(names) > 0 && !containsAny(names, append(c.Servers(), c.Project)...) {
			continue
		}
		c.CPUHistory, c.MemHistory = nil, nil
		shown = append(shown, c)
	}
	d.Containers = shown
	if *asJSON {
		return printJSON(e, d)
	}
	if d.Status != docker.Ready {
		msg := d.Status
		if d.Error != "" {
			msg += ": " + d.Error
		}
		fmt.Fprintf(e.errOut, "%s %s (%s)\n", e.paint(red, "docker"), msg, d.Engine)
		return nil
	}
	if len(shown) == 0 {
		fmt.Fprintln(e.out, "No containers.")
		return nil
	}
	nameW, serverW := 4, 1
	for _, c := range shown {
		nameW, serverW = max(nameW, len(c.Name)), max(serverW, len(c.Server))
	}
	for _, c := range shown {
		dot := e.paint(dim, "○")
		switch {
		case c.Failed, c.State == "restarting", c.State == "running" && c.Health == "unhealthy":
			dot = e.paint(red, "●")
		case c.State == "running":
			dot = e.paint(green, "●")
		}
		server := c.Server
		if server == "" {
			server = "-"
		}
		fmt.Fprintf(e.out, "  %s %-*s  %-*s  %s\n", dot, nameW, plain(c.Name), serverW, plain(server), plain(c.Status))
	}
	return nil
}

func containsAny(names []string, values ...string) bool {
	for _, n := range names {
		for _, v := range values {
			if v != "" && strings.EqualFold(n, v) {
				return true
			}
		}
	}
	return false
}

// followLogs prints a log WebSocket's output to out until it closes. With
// scrollback the first message is the scrollback, of which the last n
// lines are printed. Text messages report errors (a container's stream).
// strip turns terminal output into plain text when it does not go to a
// terminal that shows color.
func followLogs(e *env, c *client.Client, out io.Writer, path string, scrollback bool, n int, strip bool) error {
	ws, err := c.DialWebSocket(e.ctx, path)
	if err != nil {
		return err
	}
	defer ws.CloseNow()
	ws.SetReadLimit(-1)
	if scrollback {
		if _, backlog, err := ws.Read(e.ctx); err == nil {
			for _, l := range supervisor.PlainLines(backlog, n) {
				fmt.Fprintln(out, l)
			}
		}
	}
	strip = strip && (!isTerminal(os.Stdout) || !e.color)
	for {
		kind, data, err := ws.Read(e.ctx)
		if err != nil {
			return nil
		}
		if kind == websocket.MessageText {
			var status struct {
				T string `json:"t"`
				D string `json:"d"`
			}
			if json.Unmarshal(data, &status) == nil && status.T == "error" {
				fmt.Fprintln(e.errOut, status.D)
			}
			continue
		}
		if strip {
			data = []byte(supervisor.StripANSI(strings.ReplaceAll(string(data), "\r\n", "\n")))
		}
		_, _ = out.Write(data)
	}
}

func cmdContainerAction(e *env, action string, args []string) error {
	fs := flag.NewFlagSet("containers "+action, flag.ContinueOnError)
	build := fs.Bool("build", false, "build the service image before recreating")
	pull := fs.Bool("pull", false, "pull the service image before recreating")
	names, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(names) != 1 {
		return fmt.Errorf("usage: containers %s <name> [--build] [--pull]", action)
	}
	c, err := e.client()
	if err != nil {
		return err
	}
	result, err := c.ContainerAction(e.ctx, names[0], action, *build, *pull)
	if result.Output != "" {
		fmt.Fprintln(e.out, result.Output)
	}
	return err
}
