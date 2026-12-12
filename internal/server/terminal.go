package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/coder/websocket"
	"github.com/padmk/portside/internal/logbuf"
)

// ── logs and terminal ────────────────────────────────────────────────────

func (s *Server) logs(w http.ResponseWriter, r *http.Request) {
	lb, ok := s.sup.Logs(r.PathValue("name"))
	if !ok {
		fail(w, http.StatusNotFound, errors.New("unknown server"))
		return
	}
	if r.URL.Query().Get("raw") == "1" {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(lb.Raw())
		return
	}
	q, err := parseLogQuery(r)
	if err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	writeLines(w, q, lb.TimedLines())
}

func (s *Server) clearLogs(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.sup.Logs(r.PathValue("name")); !ok {
		fail(w, http.StatusNotFound, errors.New("unknown server"))
		return
	}
	if err := s.sup.ClearLogs(r.PathValue("name")); err != nil {
		fail(w, http.StatusServiceUnavailable, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// TermMsg is a client message of a terminal WebSocket, sent as JSON text.
type TermMsg struct {
	T    string `json:"t"` // "i" input, "r" resize
	D    string `json:"d,omitempty"`
	Cols uint16 `json:"c,omitempty"`
	Rows uint16 `json:"r,omitempty"`
}

// TermStatus is a server message of a terminal WebSocket, sent as JSON
// text: "run" follows the scrollback and names the run the stream is
// bound to ("" for none); "ended" says why the stream ends, before the
// daemon closes it.
type TermStatus struct {
	T string `json:"t"`
	D string `json:"d"`
}

// terminal streams a server's raw output as binary messages (scrollback
// first) and accepts keystrokes and resize requests as JSON text messages.
// The stream is bound to the run that held the server's name when it was
// opened: it shows that run's own output, its keystrokes and resizes reach
// only that run, and it ends, after the run's last output, once that
// output is final. A stream opened while no run was live shows the
// server's log and ends when a run starts. Either way the client opens a
// new stream for what follows.
func (s *Server) terminal(w http.ResponseWriter, r *http.Request) {
	t, ok := s.sup.Terminal(r.PathValue("name"))
	if !ok {
		fail(w, http.StatusNotFound, errors.New("unknown server"))
		return
	}
	defer t.Close()
	readOnly := r.URL.Query().Get("readonly") == "1"
	run := t.Run()
	stream(w, r, logStream{lb: t.Output(), run: &run, ended: t.Ended(), why: t.Why, input: func(m TermMsg) {
		switch m.T {
		case "i":
			if !readOnly {
				_ = t.Input([]byte(m.D)) // a stream whose run is gone takes no input; it ends
			}
		case "r":
			t.Resize(m.Cols, m.Rows)
		}
	}})
}

// streamBuffer sends a log buffer over a WebSocket: the scrollback, then
// live output, coalescing bursts. Text messages from the client go to input.
func streamBuffer(w http.ResponseWriter, r *http.Request, lb *logbuf.LogBuffer, input func(TermMsg)) {
	stream(w, r, logStream{lb: lb, input: input})
}

// logStream is what stream sends: a log buffer, and with ended a signal
// after which the stream ends with why's reason; with run the run it is
// bound to, announced after the scrollback.
type logStream struct {
	lb    *logbuf.LogBuffer
	input func(TermMsg)
	run   *string
	ended <-chan struct{}
	why   func() string
}

func stream(w http.ResponseWriter, r *http.Request, ls logStream) {
	c, ok := acceptTerminal(w, r)
	if !ok {
		return
	}
	defer c.CloseNow()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	backlog, ch := ls.lb.Subscribe()
	defer ls.lb.Unsubscribe(ch)
	// With always=1 the scrollback is sent even when empty, so a client can
	// tell it apart from live output.
	if r.URL.Query().Get("tail") != "0" && (len(backlog) > 0 || r.URL.Query().Get("always") == "1") {
		if err := c.Write(ctx, websocket.MessageBinary, backlog); err != nil {
			return
		}
	}
	if ls.run != nil && writeStatus(ctx, c, TermStatus{T: "run", D: *ls.run}) != nil {
		return
	}
	go readTermMsgs(ctx, cancel, c, ls.input)
	send := func(chunk []byte) error {
		buf := chunk
	drain:
		for len(buf) < 256<<10 {
			select {
			case more := <-ch:
				buf = append(buf, more...)
			default:
				break drain
			}
		}
		return writeOutput(ctx, c, buf)
	}
	for {
		select {
		case <-ctx.Done():
			return
		case chunk := <-ch:
			if send(chunk) != nil {
				return
			}
		case <-ls.ended:
			// The output written before the end is in ch already.
			for drained := false; !drained; {
				select {
				case chunk := <-ch:
					if send(chunk) != nil {
						return
					}
				default:
					drained = true
				}
			}
			if writeStatus(ctx, c, TermStatus{T: "ended", D: ls.why()}) == nil {
				_ = c.Close(websocket.StatusNormalClosure, "session ended")
			}
			return
		}
	}
}

// writeStatus writes a status message to a terminal stream.
func writeStatus(ctx context.Context, c *websocket.Conn, st TermStatus) error {
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return writeMessage(ctx, c, websocket.MessageText, data)
}

// acceptTerminal accepts the WebSocket of a terminal stream.
func acceptTerminal(w http.ResponseWriter, r *http.Request) (*websocket.Conn, bool) {
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return nil, false
	}
	c.SetReadLimit(1 << 16)
	return c, true
}

// writeMessage writes one message to a terminal stream, giving up after
// ten seconds.
func writeMessage(ctx context.Context, c *websocket.Conn, typ websocket.MessageType, b []byte) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return c.Write(ctx, typ, b)
}

// writeOutput writes terminal output as a binary message.
func writeOutput(ctx context.Context, c *websocket.Conn, b []byte) error {
	return writeMessage(ctx, c, websocket.MessageBinary, b)
}

// readTermMsgs decodes client messages into input (nil drops them) until
// the socket closes, then cancels.
func readTermMsgs(ctx context.Context, cancel context.CancelFunc, c *websocket.Conn, input func(TermMsg)) {
	defer cancel()
	for {
		_, data, err := c.Read(ctx)
		if err != nil {
			return
		}
		var m TermMsg
		if json.Unmarshal(data, &m) == nil && input != nil {
			input(m)
		}
	}
}
