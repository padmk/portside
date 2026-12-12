package daemon

import (
	"time"

	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/paths"
	"github.com/padmk/portside/internal/supervisor"
)

// stopAllWait bounds a stop-all of a configuration from when it begins;
// tests shorten it.
var stopAllWait = supervisor.StopAllWait

// StopConfig is the configuration a stop reads: the file's, or the last
// one that loaded when it does not load (the daemon runs on that one).
// Reading it writes nothing for a config that does not load.
func StopConfig(cfgPath string) *config.Config {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		cfg, _ = config.LoadRecoverable(cfgPath, paths.StateDir())
	}
	return cfg
}

// StopAllDeadline is the one absolute deadline of a stop-all of cfg that
// begins now: the asked daemon's exit, the lock and the verdict all fall
// within it.
func StopAllDeadline(cfg *config.Config) time.Time {
	return time.Now().Add(stopAllWait(cfg, paths.StateDir()))
}
