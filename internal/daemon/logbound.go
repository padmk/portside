package daemon

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"log"
	"os"
	"time"

	"golang.org/x/sys/unix"

	"github.com/padmk/portside/internal/paths"
)

// The daemon appends to daemon.log for as long as it is installed, and so
// does every process that writes to its standard error. Past maxLog the file
// keeps its newest keptLog bytes.
const (
	maxLog  = 8 << 20
	keptLog = 256 << 10
	logTick = time.Hour
)

// boundLog trims the daemon's log, which out appends to, now and every hour
// until ctx ends.
func boundLog(ctx context.Context, out *os.File) {
	t := time.NewTicker(logTick)
	defer t.Stop()
	for {
		if err := trimLog(out, paths.DaemonLog(), maxLog, keptLog); err != nil {
			log.Printf("trimming the daemon log: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// trimLog cuts the file at path to the whole lines in its last kept bytes
// once it is larger than limit. It does so only when out, the daemon's
// output, is that very file in append mode: the service manager and the
// commands that start a daemon hold it open, so it is cut in place, and a
// writer without append mode would go on past the cut. A line written during
// the cut may be lost.
func trimLog(out *os.File, path string, limit, kept int64) error {
	own, err := out.Stat()
	if err != nil {
		return err
	}
	if !own.Mode().IsRegular() || own.Size() <= limit {
		return nil
	}
	if flags, err := unix.FcntlInt(out.Fd(), unix.F_GETFL, 0); err != nil || flags&unix.O_APPEND == 0 {
		return err
	}
	f, err := os.OpenFile(path, os.O_RDWR, paths.FileMode)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // the output goes to another file
	}
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(own, st) {
		return nil
	}
	tail := make([]byte, kept)
	n, err := f.ReadAt(tail, st.Size()-kept)
	if err != nil {
		return err
	}
	tail = tail[:n]
	if i := bytes.IndexByte(tail, '\n'); i >= 0 && i+1 < len(tail) {
		tail = tail[i+1:]
	}
	// Written over the start first, so the file is never without its newest
	// lines and what others append meanwhile does not come before them.
	if _, err := f.WriteAt(tail, 0); err != nil {
		return err
	}
	return f.Truncate(int64(len(tail)))
}
