package api

import (
	"github.com/padmk/portside/internal/agentsetup"
	"github.com/padmk/portside/internal/remote"
	"github.com/padmk/portside/internal/share"
)

// RemoteOverview is the answer of GET /api/remote.
type RemoteOverview struct {
	Share      share.Status `json:"share"`
	Connection *remote.Info `json:"connection"`
}

// Peers is a scan of the tailnet with the request that has a coding
// agent set up Tailscale, sharing and pairing.
type Peers struct {
	remote.Discovery
	Prompt string `json:"prompt"`
}

// Hello is what a device learns before and after pairing.
type Hello struct {
	App     string         `json:"app"`
	Version string         `json:"version"`
	Paired  bool           `json:"paired"`
	Servers *remote.Counts `json:"servers,omitempty"` // only when paired
}

// Agents is the coding-agent setup the dashboard shows: the items of the
// agents installed for this account and the prompt that has an agent do the
// whole setup.
type Agents struct {
	Items  []agentsetup.Item `json:"items"`
	Prompt string            `json:"prompt"`
}

// AuthCodeRequest asks POST /api/auth/code for a sign-in link that opens
// Next on the dashboard.
type AuthCodeRequest struct {
	Next string `json:"next"`
}

// AuthLink is the answer of POST /api/auth/code: the single-use sign-in
// link on 127.0.0.1 and the dashboard's address.
type AuthLink struct {
	Dashboard string `json:"dashboard"`
	URL       string `json:"url"`
}
