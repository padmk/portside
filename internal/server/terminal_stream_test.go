package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/padmk/portside/internal/api"
	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/supervisor"
	"github.com/padmk/portside/internal/supervisor/host"
)

// termConn is a client of a server's terminal WebSocket.
type termConn struct {
	t   *testing.T
	ws  *websocket.Conn
	ctx context.Context
	// out is the output read so far; run the run the stream is bound to;
	// ended the reason of its "ended" message, "" before one came.
	out   strings.Builder
	run   string
	ended string
}

// openTerminal opens web's terminal stream through the handler and reads
// its scrollback and its run.
func openTerminal(t *testing.T, s *Server) *termConn {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.SetPathValue("name", "web")
		s.terminal(w, r)
	}))
	t.Cleanup(ts.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(ts.URL, "http")+"/?always=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.CloseNow() })
	ws.SetReadLimit(-1)
	c := &termConn{t: t, ws: ws, ctx: ctx}
	if _, backlog, err := ws.Read(ctx); err != nil {
		t.Fatal(err)
	} else {
		c.out.Write(backlog)
	}
	if err := c.read(); err != nil || c.run == "" {
		t.Fatalf("the stream named no run: %v", err)
	}
	return c
}

// read reads one message: output, or a status.
func (c *termConn) read() error {
	kind, data, err := c.ws.Read(c.ctx)
	if err != nil {
		return err
	}
	if kind == websocket.MessageBinary {
		c.out.Write(data)
		return nil
	}
	var st api.TermStatus
	if err := json.Unmarshal(data, &st); err != nil {
		c.t.Fatalf("status %q: %v", data, err)
	}
	switch st.T {
	case "run":
		c.run = st.D
	case "ended":
		c.ended = st.D
	}
	return nil
}

// until reads until the output contains want.
func (c *termConn) until(want string) {
	c.t.Helper()
	for !strings.Contains(c.out.String(), want) {
		if err := c.read(); err != nil {
			c.t.Fatalf("stream ended before %q: %v; output %q", want, err, c.out.String())
		}
	}
}

// send sends a client message; a stream the daemon already ended may
// refuse it.
func (c *termConn) send(m api.TermMsg) {
	data, _ := json.Marshal(m)
	_ = c.ws.Write(c.ctx, websocket.MessageText, data)
}

// TestTerminalStreamEndsWithItsRun: a terminal stream is bound to the run
// it was opened for. Across a Restart, the keystrokes and the resize sent
// on it while its run is being replaced never reach the replacement, the
// stream ends with an "ended" message and a normal close after its run's
// last output, and that output does not show on the next run's stream.
func TestTerminalStreamEndsWithItsRun(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{Shell: "sh", Port: 7999, OwnEnv: true, Servers: []config.Server{{
		Name: "web", Dir: t.TempDir(), Enabled: true, Restart: config.RestartNo, Stop: 5 * time.Second,
		Cmd: `trap 'sleep 0.5; echo fin''al-output; exit 0' INT TERM HUP; echo up; while read l; do echo "got:$l"; stty size; done`,
	}}}
	s, sup, _ := newAPIServer(t, cfg, nil)
	if err := sup.Start("web", supervisor.StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitView(t, sup, "web", "running", func(v api.View) bool { return v.PID != 0 })

	old := openTerminal(t, s)
	old.send(api.TermMsg{T: "r", Cols: 100, Rows: 30})
	old.send(api.TermMsg{T: "i", D: "one\n"})
	old.until("got:one")
	old.until("30 100")

	done := make(chan error, 1)
	go func() { done <- sup.Restart("web", supervisor.StartOptions{}) }()
	waitView(t, sup, "web", "stopping", func(v api.View) bool { return v.Status == api.Stopping })
	old.send(api.TermMsg{T: "i", D: "stale\n"})
	old.send(api.TermMsg{T: "r", Cols: 77, Rows: 33})
	var err error
	for err == nil {
		err = old.read()
	}
	if websocket.CloseStatus(err) != websocket.StatusNormalClosure || old.ended != host.EndRunEnded {
		t.Fatalf("the old stream ended with %v, ended %q", err, old.ended)
	}
	if !strings.Contains(old.out.String(), "final-output") {
		t.Fatalf("the old stream lacks its run's last output: %q", old.out.String())
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	next := openTerminal(t, s)
	if next.run == old.run {
		t.Fatalf("the new stream is bound to the replaced run %s", old.run)
	}
	next.send(api.TermMsg{T: "i", D: "probe\n"})
	size := regexp.MustCompile(`got:probe\r?\n(\d+ \d+)\r?\n`)
	for !size.MatchString(next.out.String()) {
		if err := next.read(); err != nil {
			t.Fatalf("the new run printed no size: %q", next.out.String())
		}
	}
	if got := size.FindStringSubmatch(next.out.String())[1]; got != "30 100" {
		t.Fatalf("the new run's terminal is %s, want 30 100: the old stream's resize reached it", got)
	}
	if got := next.out.String(); strings.Contains(got, "stale") || strings.Contains(got, "final-output") || strings.Contains(got, "got:one") {
		t.Fatalf("the new run's stream shows the old stream's input or the old run's output: %q", got)
	}
}
