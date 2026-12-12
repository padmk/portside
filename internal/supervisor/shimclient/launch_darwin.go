package shimclient

import "github.com/padmk/portside/internal/shim"

// DetectLauncher chooses the launcher at the daemon's start. On macOS a
// shim in a new session survives every end of the daemon's launchd job
// (design section 8.1), so launches are plain.
func DetectLauncher(string) (Launcher, error) { return Launcher{Mode: shim.LaunchPlain}, nil }
