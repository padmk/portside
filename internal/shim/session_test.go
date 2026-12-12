package shim

import (
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/padmk/portside/internal/shim/core"
	"github.com/padmk/portside/internal/shim/proto"
)

// inProc is a shim run in this process, so the race detector watches its
// goroutines and the test sees every effect it carries out.
type inProc struct {
	mu   sync.Mutex
	effs []core.Effect
	done chan int
}

func (r *run) inProcess(t *testing.T) *inProc {
	t.Helper()
	lock := r.lock(t)
	p := &inProc{done: make(chan int, 1)}
	go func() {
		p.done <- Run(Config{Dir: r.dir, Lock: lock, Exe: os.Args[0], trace: func(e core.Effect) {
			p.mu.Lock()
			p.effs = append(p.effs, e)
			p.mu.Unlock()
		}})
	}()
	t.Cleanup(func() {
		select {
		case <-p.done:
		default:
			// A failed test left the server running: end the leader this
			// shim started, then wait for the shim.
			if data, err := os.ReadFile(filepath.Join(r.dir, ChildFile)); err == nil {
				var c Child
				if json.Unmarshal(data, &c) == nil {
					killPid(t, c.PID)
				}
			}
			select {
			case <-p.done:
			case <-time.After(bound):
				t.Error("the shim did not end")
			}
		}
		lock.Close()
	})
	return p
}

func (p *inProc) wait(t *testing.T) int {
	t.Helper()
	select {
	case code := <-p.done:
		p.done <- code
		return code
	case <-time.After(bound):
		t.Fatal("the shim did not end")
		return 0
	}
}

// kills is the signals the shim sent the group.
func (p *inProc) kills() []core.Sig {
	p.mu.Lock()
	defer p.mu.Unlock()
	var sigs []core.Sig
	for _, e := range p.effs {
		if k, ok := e.(core.Kill); ok {
			sigs = append(sigs, k.Sig)
		}
	}
	return sigs
}

// client is a test daemon's connection to a shim.
type client struct {
	t *testing.T
	c net.Conn
}

func dial(t *testing.T, r *run) *client {
	t.Helper()
	var c net.Conn
	eventually(t, "the socket", func() bool {
		var err error
		c, err = net.DialUnix("unix", nil, &net.UnixAddr{Name: filepath.Join(r.dir, SockFile), Net: "unix"})
		return err == nil
	})
	t.Cleanup(func() { c.Close() })
	return &client{t: t, c: c}
}

// send writes a frame; payload is raw bytes or a message to encode.
func (c *client) send(typ proto.Type, payload any) {
	c.t.Helper()
	frame, ok := payload.([]byte)
	if ok {
		frame = proto.Frame(typ, frame)
	} else {
		frame = proto.JSON(typ, payload)
	}
	_ = c.c.SetWriteDeadline(time.Now().Add(bound))
	if _, err := c.c.Write(frame); err != nil {
		c.t.Fatal(err)
	}
}

func (c *client) read() (proto.Type, []byte, error) {
	_ = c.c.SetReadDeadline(time.Now().Add(bound))
	return proto.Read(c.c)
}

// expect reads frames until one of type typ whose payload, normalized,
// is want. Status frames before it are skipped: pushes coalesce, so how
// many arrive is not fixed.
func (c *client) expect(typ proto.Type, want string) {
	c.t.Helper()
	for {
		got, payload, err := c.read()
		if err != nil {
			c.t.Fatalf("want %#x %s, read: %v", byte(typ), want, err)
		}
		if got == typ && normalize(c.t, payload) == want {
			return
		}
		if got != proto.Status {
			c.t.Fatalf("want %#x %s, got %#x %s", byte(typ), want, byte(got), payload)
		}
	}
}

// trapped is the server of these tests: it ignores TERM (and INT with
// both) from before it prints ready.
func trapped(t *testing.T, sigs string) *run {
	return newRun(t, "sh", "-c", `trap "" `+sigs+`; echo ready; exec sleep 30`)
}

// readyStatus reads statuses until one shows the server's ready line in
// the log, after the banner.
func (c *client) readyStatus() proto.StatusMsg {
	c.t.Helper()
	for {
		if st := c.status(); st.Log.Off > 7 {
			return st
		}
	}
}

func (c *client) status() proto.StatusMsg {
	c.t.Helper()
	typ, payload, err := c.read()
	var st proto.StatusMsg
	if err == nil && typ == proto.Status {
		err = json.Unmarshal(payload, &st)
	} else if err == nil {
		err = errors.New("not a status: " + string(payload))
	}
	if err != nil {
		c.t.Fatal(err)
	}
	return st
}

// closed reads to the end of the connection; no frame may come first but
// a status.
func (c *client) closed() {
	c.t.Helper()
	for {
		typ, payload, err := c.read()
		if err != nil {
			if errors.Is(err, os.ErrDeadlineExceeded) {
				c.t.Fatal("the shim did not close the connection")
			}
			return
		}
		if typ != proto.Status {
			c.t.Fatalf("want the end, got %#x %s", byte(typ), payload)
		}
	}
}

// normalize sorts a payload's keys and replaces the values that differ
// between runs, the group id and the exit's time, with "*".
func normalize(t *testing.T, payload []byte) string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(payload, &m); err != nil {
		t.Fatal(err)
	}
	if _, ok := m["pgid"]; ok {
		m["pgid"] = "*"
	}
	if exit, ok := m["exit"].(map[string]any); ok {
		exit["at"] = "*"
	}
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func sigReq(n uint64, sig string) proto.SignalMsg { return proto.SignalMsg{N: n, Sig: sig} }

// TestGoldenTranscript is one session of level 1 from the hello to the
// end of the run.
func TestGoldenTranscript(t *testing.T) {
	r := trapped(t, "TERM")
	p := r.inProcess(t)
	c := dial(t, r)
	if st, err := os.Stat(filepath.Join(r.dir, SockFile)); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("the socket's mode is %v (%v), want 0600", st.Mode().Perm(), err)
	}
	const id = `"id":"0123456789abcdef"`
	const logMark = `"log":{"gen":1,"lost":0,"off":14}` // the banner, then "ready\r\n"
	steps := []struct {
		send    proto.Type
		payload any
		recv    proto.Type
		want    string
	}{
		{send: proto.Hello, payload: proto.HelloMsg{Proto: 1}},
		{recv: proto.Status, want: `{` + id + `,"lastSig":0,` + logMark + `,"members":-1,"pgid":"*","phase":"running","proto":1}`},
		{send: 0x20, payload: []byte{}},
		{recv: proto.Error, want: `{"code":"unknown_type","err":"type 0x20"}`},
		{send: proto.Resize, payload: proto.ResizeMsg{Cols: 100, Rows: 40}},
		{send: proto.Signal, payload: sigReq(1, proto.SigTerm)},
		{recv: proto.Ack, want: `{"n":1,"result":"delivered"}`},
		{recv: proto.Status, want: `{` + id + `,"lastKind":"TERM","lastSig":1,` + logMark + `,"members":1,"pgid":"*","phase":"running","proto":1}`},
		{send: proto.Signal, payload: sigReq(2, proto.SigKill)},
		{recv: proto.Ack, want: `{"n":2,"result":"delivered"}`},
		{recv: proto.Status, want: `{"exit":{"at":"*","signal":"SIGKILL"},` + id + `,"lastKind":"KILL","lastSig":2,` + logMark + `,"members":0,"pgid":"*","phase":"ending","proto":1}`},
	}
	for _, s := range steps {
		if s.send != 0 {
			c.send(s.send, s.payload)
		} else {
			c.expect(s.recv, s.want)
		}
	}
	c.closed()
	if code := p.wait(t); code != 0 {
		t.Fatalf("Run returned %d, want 0", code)
	}
}

// TestClosedConnectionsFramesComeFirst: frames a connection wrote before it
// closed are handled before the next connection's hello is answered, even
// when that hello was written before the close and the shim had not yet
// accepted either connection.
func TestClosedConnectionsFramesComeFirst(t *testing.T) {
	r := trapped(t, "INT TERM")
	p := r.inProcess(t)
	held := dial(t, r) // keeps the session busy while the others queue
	held.send(proto.Hello, proto.HelloMsg{Proto: 1})
	held.readyStatus()

	a := dial(t, r)
	a.send(proto.Hello, proto.HelloMsg{Proto: 1})
	a.send(proto.Signal, sigReq(1, proto.SigTerm))
	a.send(proto.Input, []byte("x"))
	a.send(proto.Signal, sigReq(2, proto.SigInt))
	a.send(proto.Signal, sigReq(3, proto.SigTerm))
	b := dial(t, r)
	b.send(proto.Hello, proto.HelloMsg{Proto: 1})
	a.c.Close() // unanswered: every reply to a fails
	held.c.Close()

	if st := b.status(); st.LastSig != 3 {
		t.Fatalf("the next hello's status has lastSig %d, want 3", st.LastSig)
	}
	b.send(proto.Signal, sigReq(4, proto.SigKill))
	b.expect(proto.Ack, `{"n":4,"result":"delivered"}`)
	b.closed()
	p.wait(t)
	if got := len(p.kills()); got != 4 {
		t.Fatalf("%d signals sent, want 4", got)
	}
}

// TestFrameBeforeHelloCloses: a first frame that is not a hello of this
// level, or no frame within the deadline, ends the connection unanswered
// but for the level's error, and the next connection is served.
func TestFrameBeforeHelloCloses(t *testing.T) {
	r := newRun(t, "sleep", "30")
	p := r.inProcess(t)

	c := dial(t, r)
	c.send(proto.Signal, sigReq(1, proto.SigKill))
	c.closed()

	c = dial(t, r)
	c.send(proto.Input, []byte("x"))
	c.closed()

	c = dial(t, r)
	c.send(proto.Hello, proto.HelloMsg{Proto: 2})
	c.expect(proto.Error, `{"code":"version","err":"this shim's protocol level is 1"}`)
	c.closed()

	c = dial(t, r)
	start := time.Now()
	c.closed()
	if waited := time.Since(start); waited < ioDeadline-100*time.Millisecond {
		t.Fatalf("a silent connection was closed after %v, before the hello deadline", waited)
	}

	if got := p.kills(); len(got) != 0 {
		t.Fatalf("signals sent before a hello: %v", got)
	}
	c = dial(t, r)
	c.send(proto.Hello, proto.HelloMsg{Proto: 1})
	c.status()
	c.send(proto.Signal, sigReq(1, proto.SigKill))
	c.expect(proto.Ack, `{"n":1,"result":"delivered"}`)
	c.closed()
	p.wait(t)
}

// TestNoSignalAfterReap sends signal requests as fast as the shim reads
// them while the leader ends: no kill follows the drain, and the shim
// reaps and ends.
func TestNoSignalAfterReap(t *testing.T) {
	r := newRun(t, "sh", "-c", `trap "" TERM; sleep 0.3`)
	p := r.inProcess(t)
	c := dial(t, r)
	c.send(proto.Hello, proto.HelloMsg{Proto: 1})
	go func() { // the replies, until the shim closes the connection
		for {
			if _, _, err := proto.Read(c.c); err != nil {
				return
			}
		}
	}()
	_ = c.c.SetWriteDeadline(time.Now().Add(bound))
	for n := uint64(1); ; n++ {
		if _, err := c.c.Write(proto.JSON(proto.Signal, sigReq(n, proto.SigTerm))); err != nil {
			break
		}
	}
	if code := p.wait(t); code != 0 {
		t.Fatalf("Run returned %d, want 0", code)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	kills, drained := 0, false
	for _, e := range p.effs {
		switch e.(type) {
		case core.Kill:
			if drained {
				t.Fatal("a kill after the drain began")
			}
			kills++
		case core.Drain:
			drained = true
		}
	}
	if kills == 0 || !drained {
		t.Fatalf("%d kills, drained %v: the requests did not race the end", kills, drained)
	}
	if end := readJSON[End](t, filepath.Join(r.dir, EndFile)); !end.Stopped {
		t.Fatalf("end.json %+v, want stopped", end)
	}
}

// TestBadFrameCloses: after the hello, a frame over the limit or a request
// that does not parse is answered with bad_frame and ends the connection.
func TestBadFrameCloses(t *testing.T) {
	r := newRun(t, "sleep", "30")
	p := r.inProcess(t)
	for _, bad := range [][]byte{
		{0, 1, 0, 1, byte(proto.Signal)}, // a length of MaxFrame+1
		proto.JSON(proto.Signal, sigReq(1, "HUP")),
	} {
		c := dial(t, r)
		c.send(proto.Hello, proto.HelloMsg{Proto: 1})
		c.status()
		_ = c.c.SetWriteDeadline(time.Now().Add(bound))
		if _, err := c.c.Write(bad); err != nil {
			t.Fatal(err)
		}
		typ, payload, err := c.read()
		for err == nil && typ == proto.Status {
			typ, payload, err = c.read()
		}
		var e proto.ErrorMsg
		if err != nil || typ != proto.Error || json.Unmarshal(payload, &e) != nil || e.Code != proto.BadFrame {
			t.Fatalf("want a bad_frame error, got %#x %s (%v)", byte(typ), payload, err)
		}
		c.closed()
	}
	c := dial(t, r)
	c.send(proto.Hello, proto.HelloMsg{Proto: 1})
	c.status()
	c.send(proto.Signal, sigReq(1, proto.SigKill))
	c.expect(proto.Ack, `{"n":1,"result":"delivered"}`)
	c.closed()
	p.wait(t)
}

func TestDiagIsCapped(t *testing.T) {
	var b strings.Builder
	w := &capped{w: &b, left: 5}
	for _, s := range []string{"abc", "defg", "h"} {
		if n, err := w.Write([]byte(s)); n != len(s) || err != nil {
			t.Fatalf("Write(%q) = %d, %v", s, n, err)
		}
	}
	if b.String() != "abcde" {
		t.Fatalf("wrote %q, want the first 5 bytes", b.String())
	}
}

// TestStatusCarriesAnySignal: input reaches the server, and a signal that
// is none a request may send still reaches the status by name.
func TestStatusCarriesAnySignal(t *testing.T) {
	r := newRun(t, "sh", "-c", `read line; kill -SEGV $$`)
	p := r.inProcess(t)
	c := dial(t, r)
	c.send(proto.Hello, proto.HelloMsg{Proto: 1})
	c.status()
	c.send(proto.Input, []byte("go\n"))
	for {
		st := c.status()
		if st.Exit != nil {
			if st.Exit.Signal != "SIGSEGV" || st.Exit.Code != nil {
				t.Fatalf("exit %+v, want SIGSEGV", *st.Exit)
			}
			break
		}
	}
	c.closed()
	p.wait(t)
}

// recv receives from ch within the bound.
func recv[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(bound):
		t.Fatal("timed out waiting for", what)
		var zero T
		return zero
	}
}

// TestInputQueuedAtCloseIsDiscarded: input a connection queued behind a
// full terminal is dropped when it ends; the write already under way
// completes. The test is the group loop, and a full pipe the terminal.
func TestInputQueuedAtCloseIsDiscarded(t *testing.T) {
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	defer pw.Close()
	filled := 0
	for {
		_ = pw.SetWriteDeadline(time.Now().Add(50 * time.Millisecond))
		n, err := pw.Write(make([]byte, 4096))
		filled += n
		if errors.Is(err, os.ErrDeadlineExceeded) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
	}
	_ = pw.SetWriteDeadline(time.Time{})

	dir, err := os.MkdirTemp("", "shim")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(dir, SockFile), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	s := newSession()
	defer func() { _ = ln.Close() }()
	defer close(s.done)
	go s.serve(ln, pw)

	c := dial(t, &run{dir: dir})
	id := recv(t, s.accepted, "the accept")
	c.send(proto.Hello, proto.HelloMsg{Proto: 1})
	recv(t, s.frames, "the hello")
	s.sendStatus(id, proto.StatusMsg{})
	c.status()
	c.send(proto.Input, []byte("first"))
	time.Sleep(100 * time.Millisecond) // the input writer takes it and blocks
	c.send(proto.Input, []byte("second"))
	time.Sleep(100 * time.Millisecond) // queued
	c.c.Close()
	recv(t, s.closed, "the close")

	var got []byte
	buf := make([]byte, 64<<10)
	for {
		_ = pr.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		n, err := pr.Read(buf)
		got = append(got, buf[:n]...)
		if err != nil {
			break
		}
	}
	if len(got) < filled || string(got[filled:]) != "first" {
		t.Fatalf("the terminal got %q after the filler, want only the write under way", got[min(filled, len(got)):])
	}
}

// TestSilentReaderIsDropped: a connection that stops reading is closed
// once a write misses its deadline, and the next connection is served.
func TestSilentReaderIsDropped(t *testing.T) {
	r := newRun(t, "yes") // a status push for every read of its output
	p := r.inProcess(t)
	silent := dial(t, r)
	silent.send(proto.Hello, proto.HelloMsg{Proto: 1})
	c := dial(t, r)
	c.send(proto.Hello, proto.HelloMsg{Proto: 1})
	c.status()
	c.send(proto.Signal, sigReq(1, proto.SigKill))
	c.expect(proto.Ack, `{"n":1,"result":"delivered"}`)
	c.closed()
	p.wait(t)
}
