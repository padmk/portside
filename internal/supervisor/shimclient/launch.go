package shimclient

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/padmk/portside/internal/app"
	"github.com/padmk/portside/internal/paths"
	"github.com/padmk/portside/internal/shim"
)

// Launcher starts shims (design sections 6.1 d3 and 8). Mode is
// shim.LaunchScope or shim.LaunchPlain, the value spec.json's launcher
// field must carry.
type Launcher struct {
	Mode string
	env  []string // added to the daemon's environment for the launch
}

// errInService is the fail-closed refusal of design section 8.2.
var errInService = errors.New("this " + app.Name + " runs inside a systemd service without a user manager, so stopping that service would kill its servers. " +
	"Enable lingering for this user or run " + app.Name + " in the user's systemd")

// chooseLauncher is the table of design section 8.2: a scope for every
// shim wherever a user manager is reachable, nothing inside a service
// without one, and plain launches elsewhere. A state directory with "$"
// cannot be named on systemd-run's command line.
func chooseLauncher(managerUp, inService bool, stateDir string) (Launcher, error) {
	switch {
	case managerUp && strings.Contains(stateDir, "$"):
		return Launcher{}, fmt.Errorf("the state directory %s contains $, which a systemd scope's command line cannot carry", stateDir)
	case managerUp:
		return Launcher{Mode: shim.LaunchScope}, nil
	case inService:
		return Launcher{}, errInService
	}
	return Launcher{Mode: shim.LaunchPlain}, nil
}

// argv is the command line that starts run id's shim from exe on the run
// directory dir.
func (l Launcher) argv(exe, id, dir string) []string {
	cmd := []string{exe, "shim", dir}
	if l.Mode != shim.LaunchScope {
		return cmd
	}
	return append([]string{"systemd-run", "--user", "--scope", "--quiet", "--collect",
		"-p", "OOMPolicy=continue", "--unit=" + shim.ScopeUnit(id), "--"}, cmd...)
}

// Start is d3: the shim exe in a new session with the run's lock as its
// standard input and shim.log as its output, in a scope when the launcher
// says so. The daemon's copy of the lock is closed either way, and after a
// fork shim.json records the shim. A failed fork is written to shim.log.
// The caller waits for the process, so it does not stay a zombie.
func (l Launcher) Start(exe string, st *Staged) (*os.Process, error) {
	defer st.CloseLock()
	log, err := os.OpenFile(filepath.Join(st.Dir, ShimLogFile), os.O_CREATE|os.O_WRONLY|os.O_APPEND|unix.O_CLOEXEC, paths.FileMode)
	if err != nil {
		return nil, err
	}
	defer log.Close()
	argv := l.argv(exe, st.ID, st.Dir)
	path, err := exec.LookPath(argv[0])
	var p *os.Process
	if err == nil {
		p, err = os.StartProcess(path, argv, &os.ProcAttr{
			Dir:   "/",
			Env:   append(os.Environ(), l.env...),
			Files: []*os.File{st.Lock, log, log},
			Sys:   &syscall.SysProcAttr{Setsid: true},
		})
	}
	if err != nil {
		fmt.Fprintf(log, "start %s: %v\n", strings.Join(argv, " "), err)
		return nil, err
	}
	if start, _, err := shim.ProcState(p.Pid); err == nil {
		_ = writeHint(st.Dir, shim.Proc{PID: p.Pid, Start: start}) // a hint only; classify never reads it
	}
	return p, nil
}

// runtimeDir is the user's runtime directory: XDG_RUNTIME_DIR, or the
// systemd default for uid.
func runtimeDir(env string, uid int) string {
	if env != "" {
		return env
	}
	return "/run/user/" + strconv.Itoa(uid)
}
