package server

import (
	"net/http"
	"strings"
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
		Name: name, Enabled: true, Restart: config.RestartNo, Stop: 5 * time.Second,
		Cmd: `trap 'sleep 1; exit 0' INT; echo up; while :; do sleep 0.1; done`,
	}
}

// A Stop by the exact name of a server the config removed, whose run still
// stops, reaches that run: the answer is not "unknown server".
func TestStopByNameReachesARemovedServerRun(t *testing.T) {
	c := removedRunner("a")
	c.Dir = t.TempDir()
	_, sup, call := newAPIServer(t, &config.Config{Shell: "sh", Port: 7999, Servers: []config.Server{c}}, nil)
	if err := sup.Start("a", supervisor.StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitView(t, sup, "a", "running", func(v api.View) bool { return v.PID != 0 })
	applyConfig(sup, &config.Config{Shell: "sh", Port: 7999})
	if code, body := call(http.MethodPost, "/api/servers/a/stop", "{}"); code != http.StatusOK {
		t.Fatalf("stop of a removed server by name: %d %s", code, body)
	}
}

// A bulk Stop of the exact name of a removed server reaches its run too.
func TestBulkStopByNameReachesARemovedServerRun(t *testing.T) {
	c := removedRunner("a")
	c.Dir = t.TempDir()
	_, sup, call := newAPIServer(t, &config.Config{Shell: "sh", Port: 7999, Servers: []config.Server{c}}, nil)
	if err := sup.Start("a", supervisor.StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitView(t, sup, "a", "running", func(v api.View) bool { return v.PID != 0 })
	applyConfig(sup, &config.Config{Shell: "sh", Port: 7999})
	if code, body := call(http.MethodPost, "/api/bulk", `{"action":"stop","names":["a"]}`); code != http.StatusOK {
		t.Fatalf("bulk stop of a removed server by name: %d %s", code, body)
	}
}

// A bulk Stop of exact server names takes a removed server's name too, as
// a bulk Stop of names does.
func TestBulkStopByExactServerReachesARemovedServerRun(t *testing.T) {
	c := removedRunner("a")
	c.Dir = t.TempDir()
	_, sup, call := newAPIServer(t, &config.Config{Shell: "sh", Port: 7999, Servers: []config.Server{c}}, nil)
	if err := sup.Start("a", supervisor.StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitView(t, sup, "a", "running", func(v api.View) bool { return v.PID != 0 })
	applyConfig(sup, &config.Config{Shell: "sh", Port: 7999})
	if code, body := call(http.MethodPost, "/api/bulk", `{"action":"stop","servers":["a"]}`); code != http.StatusOK {
		t.Fatalf("bulk stop of exact server names of a removed server: %d %s", code, body)
	}
}

// A bulk Stop of a name that is both a removed server and a group still
// stops the group's members.
func TestBulkStopOfANameSharedWithAGroupKeepsItsMembers(t *testing.T) {
	c := removedRunner("g")
	c.Dir = t.TempDir()
	member := config.Server{Name: "m1", Group: "g", Enabled: true, Restart: config.RestartNo,
		Dir: t.TempDir(), Cmd: "sleep 1000"}
	_, sup, call := newAPIServer(t, &config.Config{Shell: "sh", Port: 7999, Servers: []config.Server{c}}, nil)
	if err := sup.Start("g", supervisor.StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitView(t, sup, "g", "running", func(v api.View) bool { return v.PID != 0 })
	applyConfig(sup, &config.Config{Shell: "sh", Port: 7999, Servers: []config.Server{member}})
	code, body := call(http.MethodPost, "/api/bulk", `{"action":"stop","names":["g"]}`)
	if code != http.StatusOK || !strings.Contains(string(body), `"name":"m1"`) {
		t.Fatalf("bulk stop of a name shared with a group: %d %s, want the group's member m1", code, body)
	}
}
