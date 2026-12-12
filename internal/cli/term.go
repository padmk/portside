package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"unicode"

	"github.com/coder/websocket"
	"golang.org/x/term"

	"github.com/padmk/portside/internal/server"
)

const (
	red    = "31"
	green  = "32"
	yellow = "33"
	blue   = "34"
	dim    = "2"
)

func colorEnabled() bool {
	if os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return false
	}
	return isTerminal(os.Stdout)
}

func isTerminal(f *os.File) bool { return term.IsTerminal(int(f.Fd())) }

// confirm asks question on the terminal and reports a yes; anything else,
// an empty answer included, is a no.
func confirm(e *env, question string) bool {
	fmt.Fprint(e.out, question+" [y/N] ")
	answer, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	a := strings.ToLower(strings.TrimSpace(answer))
	return a == "y" || a == "yes"
}

// plain makes text from the daemon, a program or another computer safe to
// print in a table: control and format characters, which could move the
// cursor, clear the terminal or reorder the line, become U+FFFD. JSON output
// keeps the text as it is.
func plain(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return '\uFFFD'
		}
		return r
	}, s)
}

func (e *env) paint(code, s string) string {
	if !e.color || s == "" {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

// cmdAttach connects the local terminal to a server's pseudo-terminal: the
// one of the run live now, until that run ends (the daemon ends the stream
// after its last output and says why), Ctrl-] or a lost connection. A
// server with no live run is refused; a new run needs a new attach.
func cmdAttach(e *env, args []string) error {
	fs := flag.NewFlagSet("attach", flag.ContinueOnError)
	names, err := parse(fs, args)
	if err != nil {
		return err
	}
	if len(names) != 1 {
		return usageError{"attach takes exactly one server name"}
	}
	if !isTerminal(os.Stdin) {
		return fmt.Errorf("attach needs an interactive terminal; use `logs -f` instead")
	}
	c, err := e.client()
	if err != nil {
		return err
	}
	name := names[0]
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	ws, err := c.DialWebSocket(ctx, "/api/servers/"+url.PathEscape(name)+"/terminal")
	if err != nil {
		return err
	}
	defer ws.CloseNow()
	ws.SetReadLimit(-1)

	where := name
	if e.conn != nil {
		where += " on " + e.conn.Peer.Name
	}
	fmt.Fprintf(os.Stderr, "\x1b[2mattached to %s (Ctrl-] detaches)\x1b[0m\r\n", where)
	old, err := term.MakeRaw(int(os.Stdin.Fd()))
	if err != nil {
		return err
	}
	defer func() {
		_ = term.Restore(int(os.Stdin.Fd()), old)
		fmt.Fprintf(os.Stderr, "\r\n\x1b[2mdetached from %s\x1b[0m\n", name)
	}()

	send := func(m server.TermMsg) {
		data, _ := json.Marshal(m)
		_ = ws.Write(ctx, websocket.MessageText, data)
	}
	resize := func() {
		if w, h, err := term.GetSize(int(os.Stdout.Fd())); err == nil {
			send(server.TermMsg{T: "r", Cols: uint16(w), Rows: uint16(h)})
		}
	}
	resize()
	winch := make(chan os.Signal, 1)
	signal.Notify(winch, syscall.SIGWINCH)
	defer signal.Stop(winch)
	go func() {
		for range winch {
			resize()
		}
	}()

	go func() {
		defer cancel()
		buf := make([]byte, 4096)
		for {
			n, err := os.Stdin.Read(buf)
			if err != nil {
				return
			}
			for i := range n {
				if buf[i] == 0x1d { // Ctrl-]
					if i > 0 {
						send(server.TermMsg{T: "i", D: string(buf[:i])})
					}
					return
				}
			}
			send(server.TermMsg{T: "i", D: string(buf[:n])})
		}
	}()
	return printSession(ctx, ws, name)
}

// printSession prints an attached terminal stream until it closes. The
// scrollback waits for the run it belongs to: a server with no run shows
// none of it and is refused.
func printSession(ctx context.Context, ws *websocket.Conn, name string) error {
	var scrollback []byte
	bound := false
	for {
		kind, data, err := ws.Read(ctx)
		if err != nil {
			return nil //nolint:nilerr // a closed stream (detach, a lost daemon) ends the session; the deferred line says so
		}
		if kind != websocket.MessageText {
			if bound {
				_, _ = os.Stdout.Write(data)
			} else {
				scrollback = append(scrollback, data...)
			}
			continue
		}
		var st server.TermStatus
		if json.Unmarshal(data, &st) != nil {
			continue
		}
		switch {
		case st.T == "run" && st.D == "":
			return fmt.Errorf("%s is not running", name)
		case st.T == "run":
			bound = true
			_, _ = os.Stdout.Write(scrollback)
		case st.T == "ended":
			fmt.Fprintf(os.Stderr, "\r\n\x1b[2msession ended: %s\x1b[0m", st.D)
			return nil
		}
	}
}
