package api

import (
	"github.com/padmk/portside/internal/discover"
	"github.com/padmk/portside/internal/ports"
)

// ListenerView is a listening process annotated with what Portside knows.
type ListenerView struct {
	ports.Listener
	CwdDisplay string `json:"cwdDisplay,omitempty"`
	Server     string `json:"server,omitempty"`    // configured server owning the port
	Managed    bool   `json:"managed"`             // process started by Portside
	Via        string `json:"via,omitempty"`       // "containers" when a runtime publishes a managed compose port
	Protected  string `json:"protected,omitempty"` // why it may not be killed
	// Container is the container whose published port this is.
	Container *ContainerRef `json:"container,omitempty"`
}

// ContainerRef names a container and the server it belongs to.
type ContainerRef struct {
	Name    string `json:"name"`
	Service string `json:"service,omitempty"`
	Server  string `json:"server,omitempty"`
}

// DiscoverResult is a suggestion with a free port reserved for it.
type DiscoverResult struct {
	discover.Suggestion
	DirDisplay string `json:"dirDisplay"`
	DirConfig  string `json:"dirConfig"` // how dir would be written to the config
}

// KillRequest is a kill action's request.
type KillRequest struct {
	Port int `json:"port"`
	PID  int `json:"pid"`
	// Start is the process's identity token as the client saw it
	// (ports.Listener.Start), echoed back unchanged.
	Start string `json:"start"`
	// Force sends SIGKILL instead of SIGTERM.
	Force bool `json:"force"`
}

// KillOutcome is how a kill action ended, as its reply's code says.
type KillOutcome string

const (
	KillFree    KillOutcome = "free"      // the port is free
	KillBusy    KillOutcome = "port_busy" // still held after the wait; holder says by whom
	KillRetry   KillOutcome = "busy"      // the server holding it is in a transition; try again in a moment
	KillChanged KillOutcome = "changed"   // the port is no longer held by the process the client saw
	KillRefused KillOutcome = "refused"   // a protected process, or a request the action does not take
)

// KillReply is a kill action's reply: code KillFree with 200, otherwise an
// error with 409 (400 for a refused one).
type KillReply struct {
	Code  KillOutcome `json:"code"`
	Error string      `json:"error,omitempty"`
	// Retryable marks a KillRetry as every busy reply is marked.
	Retryable bool `json:"retryable,omitempty"`
	// Holder is the process on the port after a busy outcome.
	Holder *ports.Listener `json:"holder,omitempty"`
}

// Listeners is the answer of GET /api/listeners.
type Listeners struct {
	Listeners []ListenerView `json:"listeners"`
}

// Suggestions is the answer of GET /api/discover: the directory scanned
// and what it found.
type Suggestions struct {
	Root        string           `json:"root"`
	Suggestions []DiscoverResult `json:"suggestions"`
}

// FreePort is the answer of GET /api/free-port.
type FreePort struct {
	Port int `json:"port"`
}
