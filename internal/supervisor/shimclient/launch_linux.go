package shimclient

import (
	"os"
	"path/filepath"

	"github.com/padmk/portside/internal/shim"
)

// DetectLauncher chooses the launcher at the daemon's start (design
// section 8.2) from whether the user's systemd manager listens on its
// private socket, which systemd-run --user reaches, and whether the daemon
// runs inside a systemd service. It fails closed: an error refuses every
// start.
func DetectLauncher(stateDir string) (Launcher, error) {
	cg, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return Launcher{}, err
	}
	env := os.Getenv("XDG_RUNTIME_DIR")
	run := runtimeDir(env, os.Getuid())
	l, err := chooseLauncher(isSocket(filepath.Join(run, "systemd", "private")), shim.InService(string(cg)), stateDir)
	if l.Mode == shim.LaunchScope && env == "" {
		l.env = []string{"XDG_RUNTIME_DIR=" + run} // systemd-run --user finds the manager through it
	}
	return l, err
}

func isSocket(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode()&os.ModeSocket != 0
}
