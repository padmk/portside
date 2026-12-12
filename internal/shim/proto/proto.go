// Package proto is the shim's control protocol (design section 4): frames
// on the run's unix socket and the payloads of level 1. The level itself is
// core.Proto.
package proto

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"time"
)

// Type is a frame's type.
type Type byte

// Frame types (design section 4.2).
const (
	Hello  Type = 0x01 // daemon to shim, HelloMsg; replied with Status
	Signal Type = 0x02 // daemon to shim, SignalMsg; replied with Ack
	Input  Type = 0x10 // daemon to shim, raw bytes for the terminal
	Resize Type = 0x11 // daemon to shim, ResizeMsg
	Status Type = 0x81 // shim to daemon, StatusMsg
	Ack    Type = 0x82 // shim to daemon, AckMsg
	Error  Type = 0xFF // shim to daemon, ErrorMsg
)

// MaxFrame bounds a frame's length field, which counts the type byte and
// the payload.
const MaxFrame = 64 << 10

// ErrBadFrame is a length of 0 or over MaxFrame.
var ErrBadFrame = errors.New("bad frame length")

// HelloMsg opens a session.
type HelloMsg struct {
	Proto int `json:"proto"`
}

// Signal names a request may carry; LastKind is one of them too.
const (
	SigInt  = "INT"
	SigTerm = "TERM"
	SigKill = "KILL"
)

// SignalMsg asks the shim to signal the group; N numbers the request.
type SignalMsg struct {
	N   uint64 `json:"n"`
	Sig string `json:"sig"`
}

// ResizeMsg sets the terminal's size.
type ResizeMsg struct {
	Cols uint16 `json:"cols"`
	Rows uint16 `json:"rows"`
}

// StatusMsg is the shim's whole state.
type StatusMsg struct {
	Proto    int     `json:"proto"`
	ID       string  `json:"id"`
	Phase    string  `json:"phase"`
	PGID     int     `json:"pgid"`
	Exit     *Exit   `json:"exit,omitempty"`
	Members  int     `json:"members"` // -1 when it could not be taken
	LastSig  uint64  `json:"lastSig"`
	LastKind string  `json:"lastKind,omitempty"`
	Log      LogMark `json:"log"`
}

// Exit is the leader's end, as end.json records it: Code when it exited,
// Signal (such as "SIGSEGV") when a signal ended it.
type Exit struct {
	Code   *int      `json:"code,omitempty"`
	Signal string    `json:"signal,omitempty"`
	At     time.Time `json:"at"`
}

// LogMark is the output cursor (design section 7): the position after the
// last byte written and the bytes lost so far.
type LogMark struct {
	Gen  int64 `json:"gen"`
	Off  int64 `json:"off"`
	Lost int64 `json:"lost"`
}

// Ack results.
const (
	Delivered = "delivered"
	Empty     = "empty"
	Refused   = "refused"
	Failed    = "failed"
)

// AckMsg answers signal request N; Errno is set when it failed.
type AckMsg struct {
	N      uint64 `json:"n"`
	Result string `json:"result"`
	Errno  int    `json:"errno,omitempty"`
}

// Error codes. Version answers a hello of another protocol level.
const (
	UnknownType = "unknown_type"
	BadFrame    = "bad_frame"
	Version     = "version"
)

// ErrorMsg reports a frame the shim did not handle.
type ErrorMsg struct {
	Code string `json:"code"`
	Err  string `json:"err"`
}

// Frame encodes one frame.
func Frame(t Type, payload []byte) []byte {
	b := make([]byte, 5, 5+len(payload))
	binary.BigEndian.PutUint32(b, uint32(1+len(payload)))
	b[4] = byte(t)
	return append(b, payload...)
}

// JSON encodes one frame with v as its payload.
func JSON(t Type, v any) []byte {
	payload, err := json.Marshal(v)
	if err != nil {
		panic(err) // the message types above always marshal
	}
	return Frame(t, payload)
}

// Read reads one frame. An end of file inside a frame is
// io.ErrUnexpectedEOF.
func Read(r io.Reader) (Type, []byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n == 0 || n > MaxFrame {
		return 0, nil, ErrBadFrame
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return 0, nil, err
	}
	return Type(buf[0]), buf[1:], nil
}
