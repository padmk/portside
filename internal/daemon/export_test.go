package daemon

import (
	"time"

	"github.com/padmk/portside/internal/config"
)

// SetStopAllWait sets the bound of every stop-all from when it begins,
// and returns a function that restores the default.
func SetStopAllWait(d time.Duration) func() {
	old := stopAllWait
	stopAllWait = func(*config.Config, string) time.Duration { return d }
	return func() { stopAllWait = old }
}
