package supervisor

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/paths"
	"github.com/padmk/portside/internal/supervisor/host"
	"github.com/padmk/portside/internal/supervisor/loop"
)

// stopAllWait is the bound of a stop-all of the configured servers and
// the temporary copies: the stop ladder of the longest grace (at least
// the default), then the shutdown's margin (a daemon asked to stop first
// detaches, and every run is classified again) and Close.
func stopAllWait(servers, copies []config.Server) time.Duration {
	grace := time.Duration(loop.DefaultGrace)
	for _, sv := range slices.Concat(servers, copies) {
		grace = max(grace, sv.Stop)
	}
	return grace + time.Duration(loop.TermWait+loop.KillWait+loop.StopMargin+loop.ShutdownMargin+loop.CloseWait)
}

// StopAllWait is how long a stop-all of the state directory stateDir with
// the configuration cfg may take, from when it begins. It reads the
// temporary copies from state.json and writes nothing.
func StopAllWait(cfg *config.Config, stateDir string) time.Duration {
	var copies []config.Server
	st, _, _ := readStateFile(statePath(stateDir)) // an unreadable file adds no copy
	for _, t := range st.Temporary {
		if d, err := decodeTemporary(string(t.Definition)); err == nil {
			copies = append(copies, d.Config)
		}
	}
	return stopAllWait(cfg.Servers, copies)
}

// StopAllIn is StopAll for the state directory stateDir and the
// configuration cfg, until deadline: what `daemon stop --all`, `service
// uninstall` and a daemon started while the stop marker says `all` run,
// holding daemon.lock. The final save writes state.json as a daemon
// would.
func StopAllIn(cfg *config.Config, stateDir string, deadline time.Time) host.Verdict {
	s := &Supervisor{state: statePath(stateDir)}
	img := s.load(cfg)
	if !s.hasImage {
		img = nil
	}
	return host.StopAll(host.StopAllConfig{Shims: paths.ShimsDir(stateDir), Servers: configuredDefs(cfg), Image: img, Save: s.save, Deadline: deadline})
}

// PurgeRuns removes the shims directory of stateDir: uninstall does, as
// the holder of daemon.lock, once a stop-all succeeded.
func PurgeRuns(stateDir string) error {
	return removeAllUnder(stateDir, paths.ShimsDir(stateDir))
}

// removeAllUnder removes dir, which must be a strict descendant of root.
func removeAllUnder(root, dir string) error {
	rel, err := filepath.Rel(root, dir)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
		return fmt.Errorf("refusing to remove %s: not inside %s", dir, root)
	}
	return os.RemoveAll(dir)
}
