package shimclient

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"time"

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
	if l.Mode == shim.LaunchScope {
		l.oom = &oomProbe{try: func() (string, error) { return tryOOMPolicy(l.env) }}
	}
	return l, err
}

// tryOOMPolicy runs an empty scope with oomPolicy.
func tryOOMPolicy(env []string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "systemd-run", "--user", "--scope", "--quiet", "--collect", "-p", oomPolicy, "--", "true")
	cmd.Env = append(os.Environ(), env...)
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func isSocket(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode()&os.ModeSocket != 0
}
