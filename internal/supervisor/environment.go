package supervisor

import (
	"context"
	"slices"
	"time"

	"github.com/padmk/portside/internal/shellenv"
)

// ServersHave reports whether servers find the program name on their PATH:
// a tool only on the daemon's own PATH does not count.
func (s *Supervisor) ServersHave(name string) bool {
	return shellenv.ExecutableIn(name, shellenv.PathFor(s.Environ(), s.Config().Env)) != ""
}

// LookPath finds an executable on the user's login-shell PATH plus the
// configured path entries. It returns "" when nothing matches.
func (s *Supervisor) LookPath(name string) string {
	return shellenv.FindInPath(name, shellenv.Lookup(s.Environ(), "PATH"))
}

// Environ is the login-shell environment with the configured path entries,
// for helper commands the daemon runs on the user's behalf.
func (s *Supervisor) Environ() []string {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if env := s.environWithin(ctx); env != nil {
		return env
	}
	s.mu.Lock()
	cfg := s.appliedLocked()
	base, _ := s.env.Cached(cfg.OwnEnv)
	s.mu.Unlock()
	if base == nil {
		base = shellenv.FallbackEnviron()
	}
	return shellenv.WithPath(slices.Clone(base), cfg.PathPrepend)
}

// environWithin is Environ, or nil once ctx ends first.
func (s *Supervisor) environWithin(ctx context.Context) []string {
	for {
		// A snapshot that changes (a config applied among others) ends the
		// wait, and the next pass reads the configuration it carries.
		s.mu.Lock()
		snap := s.snap
		s.mu.Unlock()
		cfg := globalOf(snap.Applied.Global)
		base := s.env.Get(ctx, cfg.OwnEnv, snap.Changed())
		if base != nil {
			return shellenv.WithPath(slices.Clone(base), cfg.PathPrepend)
		}
		if ctx.Err() != nil {
			return nil
		}
	}
}

// launchInputs are the parts a server's environment was built from, kept so
// that stale checks compare the config's parts directly and ignore volatile
// values only in the login-shell part.
type launchInputs struct {
	Base   []string          `json:"base"`             // login-shell environment
	Path   []string          `json:"path,omitempty"`   // configured path entries
	Env    map[string]string `json:"env,omitempty"`    // global env
	Detect string            `json:"detect,omitempty"` // toolChoice key
}
