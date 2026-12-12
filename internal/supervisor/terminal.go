package supervisor

import (
	"errors"
	"time"

	"github.com/padmk/portside/internal/logbuf"
	"github.com/padmk/portside/internal/supervisor/loop"
	"github.com/padmk/portside/internal/supervisor/shimclient"
)

// Why a terminal stream ended.
const (
	EndRunEnded = "the run ended"
	EndRunNew   = "a new run started"
	EndReplaced = "the server was replaced or removed"
	// EndDetached: the daemon stopped following a run that goes on (an
	// update or a daemon stop); the next daemon shows the rest of it.
	EndDetached = "the daemon stopped following the run"
)

// errSessionEnded refuses input to a stream whose run is no longer the
// one the loop admits terminal writes for.
var errSessionEnded = errors.New("the terminal session ended")

// Terminal is a terminal stream of a server, bound when it was opened to
// the record of the server's name and to that record's live run, or to no
// run when none was live. A bound stream reads the run's own output,
// writes keystrokes and resizes only to that run, and ends once the run's
// output is final. A stream with no run reads the server's log, takes no
// keystrokes, and ends when the server's record gets a new run or is
// replaced. Either way a client opens a new stream for what follows.
type Terminal struct {
	s      *Supervisor
	name   string
	rec    *rec
	record loop.RecordID
	run    loop.RunID
	lb     *logbuf.LogBuffer
	// out is the bound run's output, nil for a stream with no run.
	out   *runOutput
	ended <-chan struct{}
	// why is set before ended is closed, for a stream with no run.
	why  string
	stop chan struct{}
}

// Terminal opens a terminal stream of the server name; false when there is
// no such server. Close releases it.
func (s *Supervisor) Terminal(name string) (*Terminal, bool) {
	s.mu.Lock()
	r := s.recs[name]
	v, _ := s.snap.view(name)
	_, _, run, _ := s.liveRunLocked(name)
	s.mu.Unlock()
	if r == nil {
		return nil, false
	}
	t := &Terminal{s: s, name: name, rec: r, record: v.ID, stop: make(chan struct{})}
	if run != "" {
		out, err := call(s.h, time.Now().Add(shimclient.IODeadline), func(h *host) *runOutput { return h.output(v.ID, run) })
		if err == nil && out != nil {
			t.run, t.lb, t.out, t.ended = run, out.lb, out, out.done
			return t, true
		}
	}
	ended := make(chan struct{})
	t.lb, t.ended = r.logs, ended
	go t.watch(v.Run, ended)
	return t, true
}

// watch ends a stream with no run once the server's record changes or
// names a run other than seen, the one it named at the stream's opening.
func (t *Terminal) watch(seen loop.RunID, ended chan struct{}) {
	ch := t.s.Subscribe()
	defer t.s.Unsubscribe(ch)
	for {
		t.s.mu.Lock()
		cur := t.s.recs[t.name]
		v, _ := t.s.snap.view(t.name)
		t.s.mu.Unlock()
		switch {
		case cur != t.rec || v.ID != t.record:
			t.why = EndReplaced
		case v.Run != "" && v.Run != seen:
			t.why = EndRunNew
		default:
			select {
			case <-t.stop:
				return
			case <-ch:
			}
			continue
		}
		close(ended)
		return
	}
}

// Close releases the stream.
func (t *Terminal) Close() {
	select {
	case <-t.stop:
	default:
		close(t.stop)
	}
}

// Run is the run the stream is bound to, "" for none.
func (t *Terminal) Run() loop.RunID { return t.run }

// Output is what the stream shows: the run's own output, else the
// server's log.
func (t *Terminal) Output() *logbuf.LogBuffer { return t.lb }

// Ended is closed once the stream has nothing more to show: its run's
// output is final, or a stream with no run is out of date. Output already
// buffered for subscribers is still to be sent.
func (t *Terminal) Ended() <-chan struct{} { return t.ended }

// Why says why the stream ended, once Ended is closed.
func (t *Terminal) Why() string {
	if t.out != nil {
		return t.out.why
	}
	return t.why
}

// conn is the connection the loop admits for the stream's run now, else
// nil.
func (t *Terminal) conn() (*shimclient.Conn, error) {
	if t.run == "" {
		return nil, errSessionEnded
	}
	conn, err := call(t.s.h, time.Now().Add(shimclient.IODeadline), func(h *host) *shimclient.Conn { return h.terminal(t.record, t.run) })
	if err != nil {
		return nil, err
	}
	if conn == nil {
		return nil, errSessionEnded
	}
	return conn, nil
}

// Input writes keystrokes to the stream's run, and only to it.
func (t *Terminal) Input(data []byte) error {
	conn, err := t.conn()
	if err != nil {
		return err
	}
	if err := conn.Input(data); err != nil {
		_ = conn.Close() // a failed write ends the connection; its reader posts the end
		return err
	}
	return nil
}

// Resize changes the terminal size of the stream's run, which the
// server's next run starts with too unless the stream's run is stopping
// (it is being replaced). A stream with no run sets only the size the
// next run starts with; one whose run is no longer admitted changes
// nothing.
func (t *Terminal) Resize(cols, rows uint16) {
	if cols < 20 || rows < 5 || cols > 500 || rows > 300 {
		return
	}
	var conn *shimclient.Conn
	if t.run != "" {
		var err error
		if conn, err = t.conn(); err != nil {
			return
		}
	}
	t.s.mu.Lock()
	if t.s.recs[t.name] == t.rec && (t.run == "" || !t.s.snap.Runs[t.run].Stopping) {
		t.rec.cols, t.rec.rows = cols, rows
	}
	t.s.mu.Unlock()
	if conn != nil && conn.Resize(cols, rows) != nil {
		_ = conn.Close() // a failed write ends the connection; its reader posts the end
	}
}
