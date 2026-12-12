package supervisor

import (
	"os"

	"golang.org/x/sys/unix"
)

// outputReader copies a server's terminal into its log.
type outputReader struct {
	f    *os.File
	logs *LogBuffer
}

func newOutputReader(f *os.File, logs *LogBuffer) *outputReader {
	return &outputReader{f: f, logs: logs}
}

// run copies until the terminal ends or is closed: the terminal is
// pollable (pollableTerminal), so closing it ends a read under way, also
// while a process that left the server's group keeps its other side open.
func (r *outputReader) run() {
	buf := make([]byte, 32*1024)
	for {
		k, err := r.f.Read(buf)
		if k > 0 {
			_, _ = r.logs.Write(buf[:k])
		}
		if err != nil {
			return
		}
	}
}

// pollableTerminal returns f's terminal as a non-blocking file that Go's
// poller serves, so that closing it ends a read under way, and closes f.
// It returns f itself when that fails.
func pollableTerminal(f *os.File) *os.File {
	rc, err := f.SyscallConn()
	if err != nil {
		return f
	}
	dup := -1
	_ = rc.Control(func(fd uintptr) { dup, _ = unix.Dup(int(fd)) })
	if dup < 0 {
		return f
	}
	unix.CloseOnExec(dup)
	if err := unix.SetNonblock(dup, true); err != nil {
		_ = unix.Close(dup)
		return f
	}
	g := os.NewFile(uintptr(dup), f.Name())
	_ = f.Close()
	return g
}

// setTerminalSize resizes the terminal without f.Fd(), which would put the
// non-blocking terminal (see pollableTerminal) back into blocking mode
// under Go's poller.
func setTerminalSize(f *os.File, cols, rows uint16) error {
	rc, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var ioErr error
	if err := rc.Control(func(fd uintptr) {
		ioErr = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, &unix.Winsize{Col: cols, Row: rows})
	}); err != nil {
		return err
	}
	return ioErr
}
