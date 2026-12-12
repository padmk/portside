package api

import (
	"time"

	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/docker"
	"github.com/padmk/portside/internal/remote"
	"github.com/padmk/portside/internal/share"
)

// Daemon identifies the daemon to clients probing the port.
type Daemon struct {
	App     string `json:"app"`
	Name    string `json:"name"`
	Version string `json:"version"`
	// API is the API version the daemon serves (APIVersion); 0 from a
	// daemon older than API versions.
	API       int       `json:"api"`
	PID       int       `json:"pid"`
	Port      int       `json:"port"`
	StartedAt time.Time `json:"startedAt"`
	// SampleIntervalMs is the spacing of cpuHistory/memHistory samples.
	SampleIntervalMs int `json:"sampleIntervalMs"`
	// IdleSampleIntervalMs is the spacing of usage samples while no client
	// shows usage. Its presence tells events clients they may send
	// {"usage": bool} to say whether they show usage now.
	IdleSampleIntervalMs int `json:"idleSampleIntervalMs"`
}

// State is everything the dashboard renders.
type State struct {
	Warnings []string   `json:"warnings,omitempty"`
	Daemon   Daemon     `json:"daemon"`
	Config   ConfigInfo `json:"config"`
	Servers  []View     `json:"servers"`
	Groups   []string   `json:"groups"`
	// GroupActions is, for each group the servers are in ("" for those
	// without one), how many members each group action applies to, so
	// clients offer a group's actions without picking its members.
	GroupActions map[string]GroupActions `json:"groupActions"`
	Docker       docker.State            `json:"docker"`
	// Remote is the connection to another device, null when there is none.
	Remote *remote.Info `json:"remote"`
	// Paired lists the devices paired with this computer and whether each is
	// connected; never sent to those devices.
	Paired []share.DeviceStatus `json:"paired,omitempty"`
}

// ConfigInfo describes the loaded configuration file.
type ConfigInfo struct {
	Path        string   `json:"path"`
	PathDisplay string   `json:"pathDisplay"`
	Root        string   `json:"root"`
	Error       string   `json:"error,omitempty"`
	Warnings    []string `json:"warnings,omitempty"`
	StateDir    string   `json:"stateDir"`
	// Revision changes whenever the file's text changes.
	Revision string `json:"revision"`
	// Notify mirrors the notify setting for clients that notify themselves.
	Notify bool `json:"notify"`
}

type Error struct {
	Error string `json:"error"`
	Code  string `json:"code,omitempty"`
	// Retryable: the same request may succeed when sent again in a moment.
	Retryable bool `json:"retryable,omitempty"`
}

// SettingsView is the top-level settings as written, the values in effect
// for those not set, and the revision of the file they were read from.
type SettingsView struct {
	Values   config.Settings `json:"values"`
	Defaults config.Settings `json:"defaults"`
	Revision string          `json:"revision"`
}

// ConfigDoc is GET /api/config: the configuration file's text and
// revision.
type ConfigDoc struct {
	Path     string `json:"path"`
	Revision string `json:"revision"`
	Text     string `json:"text"`
}

// ConfigUpdate is PUT /api/config: the new text, written only while the
// file is still at Revision.
type ConfigUpdate struct {
	Text     string `json:"text"`
	Revision string `json:"revision"`
}

// SettingsUpdate is PUT /api/settings: the top-level settings, written
// only while the file is still at Revision.
type SettingsUpdate struct {
	config.Settings
	Revision string `json:"revision"`
}

// ServerUpdate is PUT /api/servers/{name}: the server as written, saved
// only while the file is still at Revision.
type ServerUpdate struct {
	config.Spec
	Revision string `json:"revision"`
}
