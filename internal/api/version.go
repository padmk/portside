// Package api holds the shapes of the daemon's HTTP API that its Go
// clients share with the server (internal/server): each JSON field is
// declared here once. The dashboard (web/src/api/types.ts) and the macOS
// app mirror them by hand.
package api

import (
	"fmt"

	"github.com/padmk/portside/internal/app"
)

// APIVersion is the version of the API this daemon serves, sent as `api` in
// GET /api/health and in every state's `daemon`. Raise it when clients
// built before a change would misread the state or the requests they send
// would mean something else; each client refuses to drive a daemon below
// the version it needs.
//
// 1: every view carries its rules, the state carries `groupActions`, and
// a bulk request's `groups` take the members GroupTargets picks.
// 2: starts and restarts take no `takeover`; POST /api/listeners/kill
// frees a port for the listener a client saw (`port`, `pid`, `start`),
// with `force` and `thenStart`, and listeners carry their `start`.
// 3: POST /api/listeners/kill starts nothing; a request with `thenStart`
// is refused, and a client sends its own Start once the port is free.
// 4: POST /api/bulk takes `wait` and `timeout` and answers each start or
// restart for the run it admitted once that run is ready; an ensure with
// `wait` is refused.
const APIVersion = 4

// MinAPI is the oldest API version the command-line tool and the terminal
// UI of this build read and drive: `up --wait` and `restart --wait` send
// a bulk `wait`, which an older daemon ignores.
const MinAPI = 4

// OlderAPIError is a daemon whose API is older than MinAPI.
type OlderAPIError struct {
	Version string
	API     int
}

func (e *OlderAPIError) Error() string {
	return fmt.Sprintf("the daemon runs version %s, too old for this %s (%s); `%s daemon restart` on its computer updates it",
		e.Version, app.ID, app.Version, app.ID)
}

// CheckAPI returns an *OlderAPIError for a daemon whose API is older than
// MinAPI (one from before API versions reports none, 0).
func CheckAPI(h Daemon) error {
	if h.API < MinAPI {
		return &OlderAPIError{Version: h.Version, API: h.API}
	}
	return nil
}
