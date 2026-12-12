package shimclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/padmk/portside/internal/shim"
	"github.com/padmk/portside/internal/shim/core"
	"github.com/padmk/portside/internal/shim/proto"
)

// IODeadline bounds a dial, every write and every reply the daemon waits
// for (design section 4.1).
const IODeadline = 2 * time.Second

// Conn is one control connection to a run's shim, from a process of the
// same user. Writes are serialized and each has IODeadline; a failed
// write leaves the connection to be closed.
type Conn struct {
	c  *net.UnixConn
	mu sync.Mutex // one write at a time
}

// Dial connects to the shim of run directory dir and checks that the
// peer runs as this user.
func Dial(ctx context.Context, dir string) (*Conn, error) {
	return dial(ctx, filepath.Join(dir, shim.SockFile), os.Getuid())
}

func dial(ctx context.Context, path string, uid int) (*Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, IODeadline)
	defer cancel()
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	uc := c.(*net.UnixConn) // a "unix" dial returns one
	peer, err := shim.PeerUID(uc)
	if err == nil && peer != uid {
		err = fmt.Errorf("%s is served by user %d, not %d", path, peer, uid)
	}
	if err != nil {
		_ = uc.Close() // never used
		return nil, err
	}
	return &Conn{c: uc}, nil
}

// Close closes the connection; a Read under way returns.
func (c *Conn) Close() error { return c.c.Close() }

// SetReadDeadline bounds the Reads from now on; the zero time removes the
// bound.
func (c *Conn) SetReadDeadline(t time.Time) error { return c.c.SetReadDeadline(t) }

func (c *Conn) write(frame []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.c.SetWriteDeadline(time.Now().Add(IODeadline)); err != nil {
		return err
	}
	_, err := c.c.Write(frame)
	return err
}

// Hello opens the session at this daemon's protocol level; the reply is a
// Status, or an Error with code "version" from a shim of another level.
func (c *Conn) Hello() error { return c.hello(core.Proto) }

func (c *Conn) hello(level int) error {
	return c.write(proto.JSON(proto.Hello, proto.HelloMsg{Proto: level}))
}

// Signal asks for sig on the group under request number n; the reply is
// an Ack with n.
func (c *Conn) Signal(n uint64, sig core.Sig) error {
	name, ok := sigNames[sig]
	if !ok {
		return fmt.Errorf("unknown signal %d", sig)
	}
	return c.write(proto.JSON(proto.Signal, proto.SignalMsg{N: n, Sig: name}))
}

// Input sends bytes for the server's terminal, in frames of at most
// proto.MaxFrame.
func (c *Conn) Input(p []byte) error {
	for len(p) > 0 {
		n := min(len(p), proto.MaxFrame-1)
		if err := c.write(proto.Frame(proto.Input, p[:n])); err != nil {
			return err
		}
		p = p[n:]
	}
	return nil
}

// Resize sets the terminal's size.
func (c *Conn) Resize(cols, rows uint16) error {
	return c.write(proto.JSON(proto.Resize, proto.ResizeMsg{Cols: cols, Rows: rows}))
}

// Frame is a frame the shim sent: Status, Ack or Error.
type Frame interface{ isFrame() }

// Status is the shim's whole state with its output cursor and, when the
// leader has ended, the time it ended.
type Status struct {
	core.Status
	Log    proto.LogMark
	ExitAt time.Time
}

// Ack answers signal request N; Errno is set when it failed.
type Ack struct {
	N      uint64
	Result core.Result
	Errno  int
}

// Error is a frame the shim did not handle. After a hello, code
// proto.Version means the shim is of another protocol level.
type Error struct{ Code, Err string }

func (Status) isFrame() {}
func (Ack) isFrame()    {}
func (Error) isFrame()  {}

// Version reports a shim of another protocol level.
func (e Error) Version() bool { return e.Code == proto.Version }

// errBadReply is a frame the shim should not have sent: the connection is
// to be closed.
var errBadReply = errors.New("bad frame from the shim")

// Read reads the next frame. An error ends the connection: end of file,
// a missed read deadline, or a frame this level does not know.
func (c *Conn) Read() (Frame, error) {
	t, payload, err := proto.Read(c.c)
	if err != nil {
		return nil, err
	}
	switch t {
	case proto.Status:
		var m proto.StatusMsg
		if err := json.Unmarshal(payload, &m); err != nil {
			return nil, fmt.Errorf("%w: status: %w", errBadReply, err)
		}
		return decodeStatus(m)
	case proto.Ack:
		var m proto.AckMsg
		if err := json.Unmarshal(payload, &m); err != nil {
			return nil, fmt.Errorf("%w: ack: %w", errBadReply, err)
		}
		r, ok := resultByName[m.Result]
		if !ok {
			return nil, fmt.Errorf("%w: ack result %q", errBadReply, m.Result)
		}
		return Ack{N: m.N, Result: r, Errno: m.Errno}, nil
	case proto.Error:
		var m proto.ErrorMsg
		if err := json.Unmarshal(payload, &m); err != nil {
			return nil, fmt.Errorf("%w: error: %w", errBadReply, err)
		}
		return Error{Code: m.Code, Err: m.Err}, nil
	case proto.Hello, proto.Signal, proto.Input, proto.Resize: // the daemon's own types
	}
	return nil, fmt.Errorf("%w: type %#x", errBadReply, byte(t))
}

var (
	sigNames     = map[core.Sig]string{core.SigInt: proto.SigInt, core.SigTerm: proto.SigTerm, core.SigKill: proto.SigKill}
	sigByName    = map[string]core.Sig{proto.SigInt: core.SigInt, proto.SigTerm: core.SigTerm, proto.SigKill: core.SigKill}
	resultByName = map[string]core.Result{proto.Delivered: core.Delivered, proto.Empty: core.Empty, proto.Refused: core.Refused, proto.Failed: core.Failed}
	phaseByName  = func() map[string]core.Phase {
		m := map[string]core.Phase{}
		for p := core.Init; p <= core.Ended; p++ {
			m[p.String()] = p
		}
		return m
	}()
)

// decodeStatus reads a status. One of another level is returned with its
// level and id only: the run view sees the level and records the run,
// whatever the rest says.
func decodeStatus(m proto.StatusMsg) (Status, error) {
	if m.Proto != core.Proto {
		return Status{Status: core.Status{Proto: m.Proto, ID: m.ID}}, nil
	}
	st := Status{
		Status: core.Status{Proto: m.Proto, ID: m.ID, PGID: m.PGID, Members: m.Members, LastSig: m.LastSig},
		Log:    m.Log,
	}
	var ok bool
	if st.Phase, ok = phaseByName[m.Phase]; !ok {
		return Status{}, fmt.Errorf("%w: phase %q", errBadReply, m.Phase)
	}
	if m.LastKind != "" {
		if st.LastKind, ok = sigByName[m.LastKind]; !ok {
			return Status{}, fmt.Errorf("%w: last signal %q", errBadReply, m.LastKind)
		}
	}
	if m.Exit != nil {
		code, err := exitCode(m.Exit.Code, m.Exit.Signal)
		if err != nil {
			return Status{}, fmt.Errorf("%w: %w", errBadReply, err)
		}
		st.HasExit, st.ExitAt = true, m.Exit.At
		st.Exit = core.Exit{Code: code}
		if m.Exit.Code == nil {
			st.Exit.Signal = code - 128
		}
	}
	return st, nil
}
