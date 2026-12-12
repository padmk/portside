package shim

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/padmk/portside/internal/shim/core"
	"github.com/padmk/portside/internal/shim/proto"
)

// Limits of design sections 3.2 and 4.1.
const (
	ioDeadline  = 2 * time.Second // every write, and a connection's first frame
	inputLimit  = 64 << 10        // terminal input queued and not yet written
	acceptRetry = 50 * time.Millisecond
)

var (
	sigByName = map[string]core.Sig{proto.SigInt: core.SigInt, proto.SigTerm: core.SigTerm, proto.SigKill: core.SigKill}
	sigName   = map[core.Sig]string{core.SigInt: proto.SigInt, core.SigTerm: proto.SigTerm, core.SigKill: proto.SigKill}
)

// session is the session goroutine of design section 3.5 with the writers
// of its connection and of the terminal's input. It accepts one connection
// at a time, in accept order, and serves it to its end before the next:
// control frames go to the group loop one at a time, and the replies the
// group loop decides come back through sendStatus and send.
type session struct {
	accepted chan uint64
	frames   chan core.Frame
	closed   chan uint64
	done     chan struct{} // closed when the shim retires
	input    inputQueue

	mu     sync.Mutex
	cur    *conn           // the connection served, nil while accepting
	status proto.StatusMsg // the latest state the group loop sent, but the cursor
	mark   proto.LogMark   // the latest output cursor
}

func newSession() *session {
	return &session{
		accepted: make(chan uint64), frames: make(chan core.Frame), closed: make(chan uint64),
		done: make(chan struct{}), input: inputQueue{wake: make(chan struct{}, 1)},
	}
}

// conn is one connection. Its writer writes the frames queued for it, then
// the latest status when one is due, so an unsent status is replaced by a
// newer one.
type conn struct {
	id    uint64
	c     net.Conn
	wake  chan struct{} // something to write
	greet chan struct{} // closed at the hello's reply
	shut  chan struct{} // closed when the writer has closed c
	end   chan struct{} // closed when the connection's service has ended

	// Guarded by session.mu.
	queue   [][]byte
	push    bool // a status is due
	greeted bool
	closing bool // close once the queue is written
}

// send queues frame for connection id, if it is still served, and closes
// it after the frame when closing is set.
func (s *session) send(id uint64, frame []byte, closing bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cn := s.cur
	if cn == nil || cn.id != id {
		return
	}
	if frame != nil {
		cn.queue = append(cn.queue, frame)
	}
	cn.closing = cn.closing || closing
	wake(cn.wake)
}

// sendStatus records st as the latest state and pushes it to connection
// id; the first status a connection gets is its hello's reply.
func (s *session) sendStatus(id uint64, st proto.StatusMsg) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status = st
	if cn := s.cur; cn != nil && cn.id == id {
		if !cn.greeted {
			cn.greeted = true
			close(cn.greet)
		}
		cn.push = true
		wake(cn.wake)
	}
}

// cursor records the output cursor and pushes it to a greeted connection.
func (s *session) cursor(m proto.LogMark) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mark = m
	if cn := s.cur; cn != nil && cn.greeted {
		cn.push = true
		wake(cn.wake)
	}
}

func wake(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// pass hands v to the group loop; false means the shim retired first.
func pass[T any](s *session, ch chan<- T, v T) bool {
	select {
	case ch <- v:
		return true
	case <-s.done:
		return false
	}
}

// serve is the session goroutine (s8): it runs until the listener closes.
func (s *session) serve(ln *net.UnixListener, master *os.File) {
	go s.input.run(master, s.done)
	var id uint64
	for {
		c, err := ln.AcceptUnix()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			select { // a transient failure such as too many open files
			case <-time.After(acceptRetry):
				continue
			case <-s.done:
				return
			}
		}
		if uid, err := peerUID(c); err != nil || uid != os.Getuid() {
			_ = c.Close() // another user's, or one that could not be told
			continue
		}
		id++
		if !s.serveConn(&conn{
			id: id, c: c, wake: make(chan struct{}, 1),
			greet: make(chan struct{}), shut: make(chan struct{}), end: make(chan struct{}),
		}, master) {
			return
		}
	}
}

// serveConn serves cn to its end; false means the shim retired.
func (s *session) serveConn(cn *conn, master *os.File) bool {
	s.mu.Lock()
	s.cur = cn
	s.mu.Unlock()
	go s.write(cn)
	ok := s.read(cn, master)
	cn.c.Close()
	close(cn.end)
	s.input.discard()
	s.mu.Lock()
	s.cur = nil
	s.mu.Unlock()
	return ok && pass(s, s.closed, cn.id)
}

// read reads cn's frames until end of file, a bad frame or the writer's
// close (section 3.5, steps 2 and 4); false means the shim retired.
func (s *session) read(cn *conn, master *os.File) bool {
	if !pass(s, s.accepted, cn.id) {
		return false
	}
	_ = cn.c.SetReadDeadline(time.Now().Add(ioDeadline)) // a closed connection fails the read
	t, payload, err := proto.Read(cn.c)
	if err != nil {
		return true
	}
	// Any first frame goes to the group loop, which answers only a hello.
	msg := core.Msg{Kind: core.MsgBad}
	var hello proto.HelloMsg
	if t == proto.Hello && json.Unmarshal(payload, &hello) == nil {
		msg = core.Msg{Kind: core.MsgHello, Proto: hello.Proto}
	}
	if !pass(s, s.frames, core.Frame{Conn: cn.id, Msg: msg}) {
		return false
	}
	select {
	case <-cn.greet:
	case <-cn.shut:
		return true
	case <-s.done:
		return false
	}
	_ = cn.c.SetReadDeadline(time.Time{})
	for {
		t, payload, err := proto.Read(cn.c)
		switch {
		case errors.Is(err, proto.ErrBadFrame):
			return s.reject(cn, err)
		case err != nil:
			return true
		}
		switch t {
		case proto.Signal:
			var m proto.SignalMsg
			if err := json.Unmarshal(payload, &m); err != nil {
				return s.reject(cn, err)
			}
			sig, known := sigByName[m.Sig]
			if !known {
				return s.reject(cn, fmt.Errorf("unknown signal %q", m.Sig))
			}
			if !pass(s, s.frames, core.Frame{Conn: cn.id, Msg: core.Msg{Kind: core.MsgSignal, N: m.N, Sig: sig}}) {
				return false
			}
		case proto.Input:
			s.input.push(payload)
		case proto.Resize:
			var m proto.ResizeMsg
			if err := json.Unmarshal(payload, &m); err != nil {
				return s.reject(cn, err)
			}
			setSize(master, m.Cols, m.Rows)
		case proto.Hello:
			return s.reject(cn, errors.New("a second hello"))
		default:
			s.send(cn.id, proto.JSON(proto.Error, proto.ErrorMsg{Code: proto.UnknownType, Err: fmt.Sprintf("type %#x", byte(t))}), false)
		}
	}
}

// reject answers a bad frame with an error and ends cn once it is written.
func (s *session) reject(cn *conn, err error) bool {
	s.send(cn.id, proto.JSON(proto.Error, proto.ErrorMsg{Code: proto.BadFrame, Err: err.Error()}), true)
	select {
	case <-cn.shut:
		return true
	case <-s.done:
		return false
	}
}

// write writes cn's frames, each within the write deadline. A missed
// deadline ends the connection. Any other failure means the peer reads no
// more; what it sent is still read to its end, so the writer only stops
// writing. When the shim retires, what is queued is written and the
// connection closed.
func (s *session) write(cn *conn) {
	broken := false
	for {
		retired := false
		select {
		case <-cn.wake:
		case <-cn.end:
			return
		case <-s.done:
			retired = true
		}
		s.mu.Lock()
		out := cn.queue
		cn.queue = nil
		if cn.push {
			st := s.status
			st.Log = s.mark
			out = append(out, proto.JSON(proto.Status, st))
			cn.push = false
		}
		closing := cn.closing
		s.mu.Unlock()
		for _, f := range out {
			if broken {
				break
			}
			_ = cn.c.SetWriteDeadline(time.Now().Add(ioDeadline)) // a closed connection fails the write
			_, err := cn.c.Write(f)
			if errors.Is(err, os.ErrDeadlineExceeded) {
				closing = true
				break
			}
			broken = err != nil
		}
		if closing || retired {
			cn.c.Close()
			close(cn.shut)
			return
		}
	}
}

// peerUID is the user id of the process at the other end of c.
func peerUID(c *net.UnixConn) (int, error) {
	rc, err := c.SyscallConn()
	if err != nil {
		return -1, err
	}
	uid, uerr := -1, error(nil)
	if err := rc.Control(func(fd uintptr) { uid, uerr = sockPeerUID(int(fd)) }); err != nil {
		return -1, err
	}
	return uid, uerr
}

// setSize sets the terminal's size through its controlling side.
func setSize(master *os.File, cols, rows uint16) {
	rc, err := master.SyscallConn()
	if err != nil {
		return // closed: the shim retires
	}
	_ = rc.Control(func(fd uintptr) {
		_ = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, &unix.Winsize{Col: cols, Row: rows}) // a size the terminal refuses changes nothing
	})
}

// inputQueue is the input writer's queue (design section 3.2): bytes for
// the terminal, at most inputLimit of them; a frame that does not fit is
// dropped whole.
type inputQueue struct {
	mu   sync.Mutex
	buf  []byte
	wake chan struct{}
}

func (q *inputQueue) push(p []byte) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.buf)+len(p) <= inputLimit {
		q.buf = append(q.buf, p...)
		wake(q.wake)
	}
}

// discard drops what is queued; a write under way completes.
func (q *inputQueue) discard() {
	q.mu.Lock()
	q.buf = nil
	q.mu.Unlock()
}

// run is the input writer: it writes queued bytes to the terminal until
// the shim retires. A write blocks while the terminal's input is full.
func (q *inputQueue) run(master *os.File, done <-chan struct{}) {
	for {
		select {
		case <-q.wake:
		case <-done:
			return
		}
		q.mu.Lock()
		b := q.buf
		q.buf = nil
		q.mu.Unlock()
		if _, err := master.Write(b); errors.Is(err, os.ErrClosed) {
			return
		}
	}
}
