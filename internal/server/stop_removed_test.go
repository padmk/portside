package server

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/padmk/portside/internal/api"
	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/supervisor"
)

// removedRunner is a server whose stop takes about a second, so its run
// still holds its name after the config drops it.
func removedRunner(name string) config.Server {
	return config.Server{
		Name: name, ReadyLog: "up", Enabled: true, Restart: config.RestartNo, Stop: 5 * time.Second,
		Cmd: `trap 'sleep 1; exit 0' INT; echo up; while :; do sleep 0.1; done`,
	}
}

// Once the config drops a server, its retiring run is still a valid stop
// target. A bare name can also select a group in the new config.
func TestBulkStopRemovedServer(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, path, body string
		group            bool
		want             []string
	}{
		{"single", "/api/servers/a/stop", "{}", false, nil},
		{"by name", "/api/bulk", `{"action":"stop","names":["a"]}`, false, []string{"a"}},
		{"exact", "/api/bulk", `{"action":"stop","servers":["a"]}`, false, []string{"a"}},
		{"overlap", "/api/bulk", `{"action":"stop","names":["a"],"servers":["a"]}`, false, []string{"a"}},
		{"also a group", "/api/bulk", `{"action":"stop","names":["a"]}`, true, []string{"member", "a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := removedRunner("a")
			c.Dir = t.TempDir()
			sup, call := apiServer(t, &config.Config{Shell: "sh", Port: 7999, OwnEnv: true, Servers: []config.Server{c}})
			if err := sup.Start("a", supervisor.StartOptions{UntilReady: true, Timeout: 5 * time.Second}); err != nil {
				t.Fatal(err)
			}
			next := &config.Config{Shell: "sh", Port: 7999, OwnEnv: true}
			if tc.group {
				next.Servers = []config.Server{{Name: "member", Group: "a", Enabled: true, Restart: config.RestartNo, Dir: c.Dir, Cmd: "sleep 1000"}}
			}
			applyConfig(sup, next)
			code, body := call(http.MethodPost, tc.path, tc.body)
			if code != http.StatusOK {
				t.Fatalf("stop: %d %s", code, body)
			}
			if tc.want == nil {
				return
			}
			var reply api.BulkReply
			if err := json.Unmarshal(body, &reply); err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, result := range reply.Results {
				got = append(got, result.Name)
				if result.Error != "" {
					t.Errorf("%s: %s", result.Name, result.Error)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("stopped %v, want %v", got, tc.want)
			}
		})
	}
}
