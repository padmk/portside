package api

import "time"

// ContainerDetails is what the dashboard shows about one container.
type ContainerDetails struct {
	Name          string            `json:"name"`
	ID            string            `json:"id"`
	Image         string            `json:"image"`
	Command       string            `json:"command"`
	Created       time.Time         `json:"created"`
	RestartPolicy string            `json:"restartPolicy,omitempty"`
	Health        *HealthDetails    `json:"health,omitempty"`
	Error         string            `json:"error,omitempty"`
	Env           []EnvVar          `json:"env"`
	Mounts        []MountView       `json:"mounts"`
	Networks      []NetworkView     `json:"networks"`
	ConfigFiles   []string          `json:"configFiles,omitempty"`
	Labels        map[string]string `json:"labels,omitempty"`
}

// HealthDetails is the latest health check result.
type HealthDetails struct {
	Status        string `json:"status"`
	FailingStreak int    `json:"failingStreak"`
	Output        string `json:"output,omitempty"`
	ExitCode      int    `json:"exitCode"`
}

// EnvVar is one environment variable; the dashboard masks secret-looking ones.
type EnvVar struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// MountView is a volume or bind mount.
type MountView struct {
	Type        string `json:"type"`
	Name        string `json:"name,omitempty"`
	Source      string `json:"source"`
	Destination string `json:"destination"`
	ReadOnly    bool   `json:"readOnly,omitempty"`
}

// NetworkView is one network the container is attached to.
type NetworkView struct {
	Name    string   `json:"name"`
	IP      string   `json:"ip,omitempty"`
	Aliases []string `json:"aliases,omitempty"`
}
