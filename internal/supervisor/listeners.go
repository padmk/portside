package supervisor

import (
	"context"
	"fmt"
	"strings"
	"syscall"

	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/ports"
)

// IsManagedPID reports whether pid belongs to a process tree Portside runs.
func (s *Supervisor) IsManagedPID(pid int) (string, bool) {
	name, _, ok := s.ManagedRun(pid)
	return name, ok
}

// ManagedRun returns the server whose live run's process tree pid belongs
// to, and that run, which StopRun stops only while it is still the
// server's.
func (s *Supervisor) ManagedRun(pid int) (name string, run int, ok bool) {
	type root struct {
		name string
		gen  int
	}
	s.mu.Lock()
	roots := map[int]root{}
	for name, p := range s.procs {
		if p.live() != nil {
			roots[p.livePID()] = root{name: name, gen: p.gen}
		}
	}
	s.mu.Unlock()
	if len(roots) == 0 {
		return "", 0, false
	}
	table := sampleProcesses(context.Background())
	for cur, hops := pid, 0; cur > 1 && hops < 64; hops++ {
		if r, ok := roots[cur]; ok {
			return r.name, r.gen, true
		}
		ps, ok := table[cur]
		if !ok {
			break
		}
		cur = ps.ppid
	}
	return "", 0, false
}

// composeOwnsPort reports whether a container runtime holds the port for a
// server that is itself a compose stack. Its containers may still be up from
// an earlier run; "docker compose up" attaches to them instead of failing.
// When the owner is hidden, as a rootful engine's docker-proxy is from other
// accounts, published asks the engine whether a container of this server's
// compose project publishes the port.
func composeOwnsPort(name, cmd string, port int, published func(server string, port int) bool) bool {
	if !config.IsComposeCommand(cmd) {
		return false
	}
	if owner, ok := ports.Owner(context.Background(), port); ok {
		return IsContainerRuntime(owner.Command)
	}
	return published != nil && published(name, port)
}

// containerRuntimes are parts of process names that publish container ports
// on the host: Docker (docker-proxy, Docker Desktop's com.docker.backend),
// OrbStack, Colima and Lima, Podman and its port forwarders (gvproxy on a
// machine, conmon, pasta or slirp4netns rootless), and rootless Docker's
// rootlesskit and rootlessport.
var containerRuntimes = []string{"docker", "com.docke", "orbstack", "vpnkit", "colima", "lima", "podman", "gvproxy", "conmon", "pasta", "slirp4netns", "rootless"}

// IsContainerRuntime reports whether a process name belongs to a container
// engine that publishes container ports on the host.
func IsContainerRuntime(command string) bool {
	lc := strings.ToLower(command)
	for _, rt := range containerRuntimes {
		if strings.Contains(lc, rt) {
			return true
		}
	}
	return false
}

// protected process names are never killed through the kill action:
// stopping them would take down a container engine, AirPlay or the session
// rather than a stray dev server.
var protected = append([]string{"launchd", "controlce", "rapportd", "systemd"}, containerRuntimes...)

// Killable reports why a foreign listener may not be killed, or "" if it may.
func (s *Supervisor) Killable(l ports.Listener) string {
	if l.PID <= 1 || l.PID == s.selfPID {
		return "refusing to kill this process"
	}
	lc := strings.ToLower(l.Command)
	for _, p := range protected {
		if strings.Contains(lc, p) {
			return fmt.Sprintf("%s looks like a system or container service; stop it there", l.Command)
		}
	}
	return ""
}

// Foreign is a process this daemon did not start, held while a kill action
// signals it: signals reach that process only, also once its pid belongs to
// another one (foreign_linux.go, foreign_darwin.go).
type Foreign struct{ fp *foreignProcess }

// OpenForeign holds the live process pid when its start time is start, as
// ProcessStart gives it; false when the pid runs no process or another one.
// The process is held before its start time is compared, so the one
// compared is the one held.
func OpenForeign(pid int, start string) (*Foreign, bool) {
	fp, ok := openForeign(pid)
	if !ok {
		return nil, false
	}
	if start == "" || processStart(pid) != start {
		fp.close()
		return nil, false
	}
	return &Foreign{fp: fp}, true
}

// Signal sends sig to the held process while it runs.
func (f *Foreign) Signal(sig syscall.Signal) error { return f.fp.signal(sig) }

// Close lets go of the process.
func (f *Foreign) Close() { f.fp.close() }

// ProcessStart identifies the live process pid by its start time for a
// client (ports.Listener.Start); "" when it does not exist.
func ProcessStart(pid int) string { return processStart(pid) }
