package client

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/padmk/portside/internal/app"
	"github.com/padmk/portside/internal/holder"
	"github.com/padmk/portside/internal/paths"
	"github.com/padmk/portside/internal/ports"
)

// Holder is what listens on a port that this account's daemon wants.
type Holder struct {
	PID     int
	Command string
	// Own is true when lsof or ss name the listening process, it belongs to
	// this account and its command is this product's binary. A pid claimed
	// only by what answers on the port, or a process of this account that
	// forwards the port (such as an ssh tunnel to another computer's
	// daemon), is not taken for this product. Such a holder, for example a
	// daemon with another state directory, never has its port taken over:
	// moving away would leave two daemons serving one config.
	Own bool
	// StateDir is the state directory of such a daemon, when its lock file
	// can be seen among its open files.
	StateDir string
}

// Refusal explains why a daemon does not start on port while h holds it.
func (h Holder) Refusal(port int) string {
	who := fmt.Sprintf("another %s daemon of this account (pid %d", app.Name, h.PID)
	if h.StateDir != "" {
		who += ", state " + paths.ShortenHome(h.StateDir)
	}
	who += ")"
	return fmt.Sprintf("port %d is held by %s; stop that daemon first, or run this one with its own config (%s) that sets another `port`", port, who, app.Env("CONFIG"))
}

// PortHolder finds out what listens on port on loopback. Only lsof or ss
// are trusted to name the process (another account's are usually invisible
// to them), and its command name to tell whether it is this product; what
// answers on the port cannot prove either.
func PortHolder(ctx context.Context, port int) Holder {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var h Holder
	l, ok := ports.Owner(ctx, port)
	if !ok || l.PID <= 0 {
		return h
	}
	h.PID, h.Command = l.PID, l.Command
	h.Own = strings.HasPrefix(filepath.Base(h.Command), app.ID) && syscall.Kill(h.PID, 0) == nil
	if h.Own {
		h.StateDir = lockDir(ctx, h.PID)
	}
	return h
}

// lockDir returns the directory of the daemon lock that pid holds open, or "".
func lockDir(ctx context.Context, pid int) string {
	const lock = paths.LockName
	if runtime.GOOS == "linux" {
		fdDir := "/proc/" + strconv.Itoa(pid) + "/fd"
		if ents, err := os.ReadDir(fdDir); err == nil {
			for _, e := range ents {
				if t, err := os.Readlink(filepath.Join(fdDir, e.Name())); err == nil && filepath.Base(t) == lock {
					return filepath.Dir(t)
				}
			}
			return ""
		}
	}
	out, err := exec.CommandContext(ctx, "lsof", "-nP", "-a", "-p", strconv.Itoa(pid), "-Fn").Output()
	if err != nil && len(out) == 0 {
		return ""
	}
	for line := range strings.SplitSeq(string(out), "\n") {
		if n, ok := strings.CutPrefix(line, "n"); ok && filepath.Base(n) == lock {
			return filepath.Dir(n)
		}
	}
	return ""
}

// errNotOwnDaemon refuses to signal what holds the daemon's port when the
// system does not show it to be this state directory's daemon.
var errNotOwnDaemon = errors.New("the system does not show it to be this state directory's daemon, so nothing was signalled")

// ownUnproven holds the process listening on port when the system shows
// it to be this state directory's own daemon: daemon.lock is held, and the
// listener (as lsof or ss name it) is a process of this account whose
// command is this product's binary and which has this state directory's
// daemon.lock open. The process is held before those checks and its
// identity read again after them, so a pid that passed to another process
// meanwhile fails them or receives nothing. The caller closes the result.
func ownUnproven(ctx context.Context, port int) (holder.Held, int, error) {
	if !DaemonRunning() {
		return nil, 0, errNotOwnDaemon
	}
	l, ok := ports.Owner(ctx, port)
	if !ok || l.PID <= 0 {
		return nil, 0, errNotOwnDaemon
	}
	procs := holder.HostProcs()
	held, token, ok := procs.Hold(l.PID)
	if !ok {
		return nil, 0, errNotOwnDaemon
	}
	// SamePath resolves an empty path to the working directory. A missing
	// lock must fail even when the caller is in the state directory.
	dir := lockDir(ctx, l.PID)
	own := dir != "" && procs.Command(l.PID) == app.ID &&
		syscall.Kill(l.PID, 0) == nil &&
		paths.SamePath(dir, paths.StateDir()) &&
		DaemonRunning() &&
		procs.Token(l.PID) == token
	if !own {
		held.Close()
		return nil, l.PID, errNotOwnDaemon
	}
	return held, l.PID, nil
}

// OwnUnproven reports the pid of this state directory's own daemon when it
// listens on port, as ownUnproven decides; for a daemon that cannot prove
// itself over HTTP, its token file changed while it ran.
func OwnUnproven(ctx context.Context, port int) (int, bool) {
	held, pid, err := ownUnproven(ctx, port)
	if err != nil {
		return 0, false
	}
	held.Close()
	return pid, true
}

// EndUnproven sends SIGTERM to this state directory's own daemon on port
// when it cannot prove itself over HTTP, so nothing signed can stop it: a
// daemon whose token file changed while it ran. claimed is the pid the
// unproven answer named; a listener with another pid (a daemon that
// replaced it meanwhile) is left alone. SIGTERM detaches the daemon as a
// plain stop does: its servers keep running for the next daemon. Anything
// else on the port is never signalled. It returns the daemon's pid.
func EndUnproven(ctx context.Context, port, claimed int) (int, error) {
	held, pid, err := ownUnproven(ctx, port)
	if err != nil {
		return pid, err
	}
	defer held.Close()
	if pid != claimed {
		return pid, errNotOwnDaemon
	}
	if err := held.Signal(syscall.SIGTERM); err != nil {
		return pid, fmt.Errorf("signalling the daemon (pid %d): %w", pid, err)
	}
	return pid, nil
}
