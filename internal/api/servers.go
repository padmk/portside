package api

// ActionRequest is a start, stop or restart of one server.
type ActionRequest struct {
	Timeout string `json:"timeout,omitempty"`
}

// EnsureRequest is POST /api/servers/{name}/ensure.
type EnsureRequest struct {
	Timeout string `json:"timeout"`
	// Dir is the caller's checkout; another checkout of the same repository
	// gets a temporary copy of the server.
	Dir string `json:"dir,omitempty"`
	// Wait is refused: a start that waits sends its wait with it (a bulk
	// request's wait).
	Wait bool `json:"wait,omitempty"`
}

// BulkRequest is a bulk action's request: its targets are every server
// (All), or the servers that Names and Servers name (see config.Targets)
// together with the members of Groups the action applies to
// (GroupTargetNames).
type BulkRequest struct {
	Action  string   `json:"action"`
	Names   []string `json:"names"`   // each a server or a group
	Servers []string `json:"servers"` // exact server names
	Groups  []string `json:"groups"`  // group names, "" for the servers without one
	All     bool     `json:"all"`
	// Wait makes a start or restart answer each target once the run it
	// admitted is ready, within Timeout (ReadyTimeout when empty).
	Wait    bool   `json:"wait,omitempty"`
	Timeout string `json:"timeout,omitempty"`
}

type BulkResult struct {
	Name  string `json:"name"`
	Error string `json:"error,omitempty"`
	// Code and Retryable mark a busy target as fail marks a busy reply.
	Code      string `json:"code,omitempty"`
	Retryable bool   `json:"retryable,omitempty"`
	// Server is a target's view once a request that waits answered it
	// ready, so the caller shows its address without another request.
	Server *View `json:"server,omitempty"`
}

type OpenRequest struct {
	Target string `json:"target"` // "folder", "editor", "terminal", "config", "logs"
	Name   string `json:"name,omitempty"`
}

// BulkReply is the answer of POST /api/bulk: one result per target.
type BulkReply struct {
	Results []BulkResult `json:"results"`
}

// StartRefusal is a start refused with 409 because another process holds
// the server's port: why, and the server's view.
type StartRefusal struct {
	Error  string `json:"error"`
	Server *View  `json:"server"`
}

// EnabledRequest turns a server on or off for automatic starts.
type EnabledRequest struct {
	Enabled bool `json:"enabled"`
}
