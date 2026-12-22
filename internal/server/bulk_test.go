package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/padmk/portside/internal/api"
	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/docker"
	"github.com/padmk/portside/internal/remote"
	"github.com/padmk/portside/internal/share"
	"github.com/padmk/portside/internal/signing"
	"github.com/padmk/portside/internal/supervisor"
	"github.com/padmk/portside/internal/tailnet"
)

// bulkServer serves the API on 7999 for the servers of cfg; post sends a
// signed request and returns the status code.
func bulkServer(t *testing.T, cfg *config.Config) (sup *supervisor.Supervisor, post func(path, body string) int) {
	t.Helper()
	sup, call := apiServer(t, cfg)
	post = func(path, body string) int {
		code, _ := call(http.MethodPost, path, body)
		return code
	}
	return sup, post
}

// apiServer serves the API on 7999 for the servers of cfg; call sends a
// signed request and returns the status code and the body.
func apiServer(t *testing.T, cfg *config.Config) (sup *supervisor.Supervisor, call func(method, path, body string) (int, []byte)) {
	t.Helper()
	_, sup, call = newAPIServer(t, cfg, nil)
	return sup, call
}

// newAPIServer is apiServer that also returns the Server, with its options
// changed by opt first when it is not nil.
func newAPIServer(t *testing.T, cfg *config.Config, opt func(*Options)) (s *Server, sup *supervisor.Supervisor, call func(method, path, body string) (int, []byte)) {
	t.Helper()
	state := shortStateDir(t)
	sup = openSupervisor(cfg, state)
	t.Cleanup(func() { sup.Shutdown(nil) })
	token := signing.RandomHex(32)
	// A container monitor that never runs and no connection to another
	// computer, which the state reports.
	idle := docker.NewMonitor(containerTestHost{}, time.Second, func() string { return "" })
	ts := tailnet.Preloaded(&tailnet.Status{})
	o := Options{Supervisor: sup, Share: share.New(7999, state, ts), Docker: idle, Remote: remote.New(7999, state, ts), StateDir: state, Token: token, Port: 7999}
	if opt != nil {
		opt(&o)
	}
	s = New(o)
	call = func(method, path, body string) (int, []byte) {
		r := httptest.NewRequest(method, path, bytes.NewReader([]byte(body)))
		r.Host = "127.0.0.1:7999"
		signing.Sign(r.Header, token, r.Method, r.RequestURI, []byte(body), s.epoch)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w.Code, w.Body.Bytes()
	}
	return s, sup, call
}

// viewNamed returns the server named name in sup's snapshot.
func viewNamed(t *testing.T, sup *supervisor.Supervisor, name string) api.View {
	t.Helper()
	for _, v := range sup.Snapshot(7999) {
		if v.Name == name {
			return v
		}
	}
	t.Fatalf("no server %s", name)
	return api.View{}
}

// waitView waits until ok holds for the server named name.
func waitView(t *testing.T, sup *supervisor.Supervisor, name, what string, ok func(api.View) bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(viewNamed(t, sup, name)); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s: %+v", what, viewNamed(t, sup, name))
		}
	}
}

func TestBulkStartRunsSharedTaskOnce(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfg := &config.Config{Shell: "sh", Port: 7999, OwnEnv: true, Servers: []config.Server{
		{Name: "migrate", Dir: dir, Enabled: true, Restart: config.RestartNo, Oneshot: true, Cmd: "echo ran >> runs"},
		{Name: "web", Dir: dir, Enabled: true, Restart: config.RestartNo, DependsOn: []string{"migrate"}, Cmd: "exec sleep 60"},
		{Name: "api", Dir: dir, Enabled: true, Restart: config.RestartNo, DependsOn: []string{"migrate"}, Cmd: "exec sleep 60"},
	}}
	sup, call := apiServer(t, cfg)
	code, body := call(http.MethodPost, "/api/bulk", `{"action":"start","servers":["migrate","web","api"]}`)
	var reply struct {
		Results []api.BulkResult `json:"results"`
	}
	if code != http.StatusOK {
		t.Fatalf("bulk start: %d %s", code, body)
	}
	if err := json.Unmarshal(body, &reply); err != nil {
		t.Fatal(err)
	}
	if want := []api.BulkResult{{Name: "migrate"}, {Name: "web"}, {Name: "api"}}; !slices.Equal(reply.Results, want) {
		t.Fatalf("bulk results = %+v, want %+v", reply.Results, want)
	}
	for _, name := range []string{"web", "api"} {
		waitView(t, sup, name, "dependent running", func(v api.View) bool { return v.PID != 0 })
	}
	got, err := os.ReadFile(filepath.Join(dir, "runs"))
	if err != nil || string(got) != "ran\n" {
		t.Fatalf("task recorded %q (%v), want exactly one run", got, err)
	}
}

// A Stop given while a bulk restart waits for a server to exit wins: the
// server stays stopped.
func TestStopDuringBulkRestartWins(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{Shell: "sh", Port: 7999, OwnEnv: true, Servers: []config.Server{{
		Name: "web", Dir: t.TempDir(), Enabled: true, Restart: config.RestartNo, Stop: 5 * time.Second, ReadyLog: "up",
		Cmd: `trap 'sleep 1; exit 0' INT; echo up; while :; do sleep 0.1; done`,
	}}}
	sup, post := bulkServer(t, cfg)
	if err := sup.Start("web", supervisor.StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitView(t, sup, "web", "running with its trap set", func(v api.View) bool { return v.Status == api.Running })
	first := viewNamed(t, sup, "web").PID
	done := make(chan int, 1)
	go func() { done <- post("/api/bulk", `{"action":"restart","names":["web"]}`) }()
	waitView(t, sup, "web", "stopping", func(v api.View) bool { return v.Status == api.Stopping })
	if code := post("/api/servers/web/stop", "{}"); code != http.StatusOK {
		t.Fatalf("stop: %d", code)
	}
	if code := <-done; code != http.StatusOK {
		t.Fatalf("bulk restart: %d", code)
	}
	time.Sleep(200 * time.Millisecond)
	if v := viewNamed(t, sup, "web"); v.Status != api.Stopped || v.Wanted || (v.PID != 0 && v.PID != first) {
		t.Fatalf("after the restart and the stop: %s, wanted %v, pid %d", v.Status, v.Wanted, v.PID)
	}
}

// running reports which of sup's servers have a process or a start under
// way.
func running(sup *supervisor.Supervisor) map[string]bool {
	out := map[string]bool{}
	for _, v := range sup.Snapshot(7999) {
		out[v.Name] = v.Status != api.Stopped
	}
	return out
}

func TestBulkStopAllDismissesWorktreeCopies(t *testing.T) {
	t.Parallel()
	main, worktree := gitWorktree(t)
	cfg := killConfig(t, 0)
	cfg.Servers[0].Dir, cfg.Servers[0].Cmd = main, "exec sleep 30"
	sup, call := apiServer(t, cfg)
	name, err := sup.ForCheckout("web", worktree, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if err := sup.Start(name, supervisor.StartOptions{}); err != nil {
		t.Fatal(err)
	}
	code, body := call(http.MethodPost, "/api/bulk", `{"action":"stop","all":true}`)
	var reply api.BulkReply
	want := []api.BulkResult{{Name: "web"}, {Name: name}}
	if code != http.StatusOK || json.Unmarshal(body, &reply) != nil || !slices.Equal(reply.Results, want) || sup.IsTemporary(name) {
		t.Fatalf("stop all should dismiss %s and keep its origin: %d %s", name, code, body)
	}
	if !sup.Known("web") {
		t.Fatal("stop all removed the configured server")
	}
}

// Exact servers and names: a server named like a group is only that server
// in servers, and names match both.
func TestBulkTargetsByKind(t *testing.T) {
	t.Parallel()
	server := func(name, group string) config.Server {
		return config.Server{Name: name, Group: group, Dir: t.TempDir(), Enabled: true, Restart: config.RestartNo, Stop: time.Second, Cmd: "sleep 60"}
	}
	// The server api is in the group shop, and the group api holds db.
	cfg := &config.Config{Shell: "sh", Port: 7999, OwnEnv: true, Servers: []config.Server{server("api", "shop"), server("db", "api"), server("cache", "api")}}
	sup, post := bulkServer(t, cfg)
	startAll := func() {
		t.Helper()
		for _, sv := range cfg.Servers {
			if err := sup.Start(sv.Name, supervisor.StartOptions{}); err != nil {
				t.Fatal(err)
			}
			waitView(t, sup, sv.Name, "running", func(v api.View) bool { return v.PID != 0 })
		}
	}
	startAll()
	if code := post("/api/bulk", `{"action":"stop","servers":["api"]}`); code != http.StatusOK {
		t.Fatalf("stop servers [api]: %d", code)
	}
	if r := running(sup); r["api"] || !r["db"] || !r["cache"] {
		t.Errorf("stop of the server api: still running %v, want db and cache only", r)
	}
	startAll()
	if code := post("/api/bulk", `{"action":"stop","names":["api"]}`); code != http.StatusOK {
		t.Fatalf("stop names [api]: %d", code)
	}
	if r := running(sup); r["api"] || r["db"] || r["cache"] {
		t.Errorf("stop of the name api: still running %v, want none", r)
	}
	if code := post("/api/bulk", `{"action":"stop","servers":["shop"]}`); code != http.StatusNotFound {
		t.Errorf("stop servers [shop]: %d, want 404", code)
	}
}

// A group in a bulk request takes the members its action applies to
// (api.GroupTargets), which the daemon picks from its own state: a
// start leaves a disabled member out, a stop takes the members with
// something to stop and a restart the running ones, a server named like the group is not a
// member, and "" is the servers without a group. A request naming a group
// that matches nothing fails before anything happens.
func TestBulkGroupsTakeGroupTargets(t *testing.T) {
	t.Parallel()
	server := func(name, group string, enabled bool) config.Server {
		return config.Server{Name: name, Group: group, Dir: t.TempDir(), Enabled: enabled, Restart: config.RestartNo, Stop: time.Second, Cmd: "sleep 60"}
	}
	// The group shop holds the server api and the disabled web; the group
	// api, named like shop's server, holds db; blog has no group. app, in
	// the group dep, needs pg, in base, which takes a while to stop.
	pg := server("pg", "base", true)
	pg.Stop, pg.Cmd = 5*time.Second, `trap 'sleep 1; exit 0' INT; echo up; while :; do sleep 0.1; done`
	app := server("app", "dep", true)
	app.DependsOn = []string{"pg"}
	cfg := &config.Config{Shell: "sh", Port: 7999, OwnEnv: true, Servers: []config.Server{
		server("api", "shop", true), server("web", "shop", false), server("db", "api", true), server("blog", "", true), app, pg,
	}}
	sup, call := apiServer(t, cfg)
	bulk := func(body string) {
		t.Helper()
		if code, out := call(http.MethodPost, "/api/bulk", body); code != http.StatusOK {
			t.Fatalf("%s: %d %s", body, code, out)
		}
	}
	// want waits for the servers named to run and checks that no other
	// server has a process or a start under way.
	want := func(what string, names ...string) {
		t.Helper()
		for _, n := range names {
			waitView(t, sup, n, what+": "+n+" running", func(v api.View) bool { return v.PID != 0 })
		}
		time.Sleep(100 * time.Millisecond) // a start the request should not have made is under way by now
		r := running(sup)
		for _, sv := range cfg.Servers {
			if r[sv.Name] != slices.Contains(names, sv.Name) {
				t.Errorf("%s: running %v, want exactly %v", what, r, names)
				return
			}
		}
	}

	bulk(`{"action":"start","groups":["shop"]}`)
	want("start of the group shop", "api")
	bulk(`{"action":"start","groups":["api"]}`)
	want("start of the group api", "api", "db")
	bulk(`{"action":"stop","groups":["shop"]}`)
	want("stop of the group shop", "db")
	bulk(`{"action":"restart","groups":["shop"]}`)
	want("restart of the group shop with nothing running", "db")
	bulk(`{"action":"start","groups":[""]}`)
	want("start of the servers without a group", "db", "blog")

	for _, body := range []string{
		`{"action":"start","groups":["nope"]}`,
		`{"action":"start","groups":["shop","nope"]}`,
		`{"action":"start","groups":["db"]}`,
	} {
		if code, _ := call(http.MethodPost, "/api/bulk", body); code != http.StatusNotFound {
			t.Errorf("%s: %d, want 404", body, code)
		}
	}
	want("after the requests naming an unknown group", "db", "blog")

	// The state tells how many members each group action applies to; a
	// restart takes only running members.
	for _, n := range []string{"db", "blog"} {
		waitView(t, sup, n, n+" running", func(v api.View) bool { return v.Status == api.Running })
	}
	code, out := call(http.MethodGet, "/api/state", "")
	var st api.State
	if err := json.Unmarshal(out, &st); code != http.StatusOK || err != nil {
		t.Fatalf("state: %d %v", code, err)
	}
	wantActions := map[string]api.GroupActions{"shop": {Start: 1}, "api": {Stop: 1, Restart: 1}, "": {Stop: 1, Restart: 1}, "dep": {Start: 1}, "base": {Start: 1}}
	if !maps.Equal(st.GroupActions, wantActions) {
		t.Errorf("groupActions %+v, want %+v", st.GroupActions, wantActions)
	}

	// app runs while its prerequisite pg stops: the daemon would answer a
	// restart of app busy, so its view offers none and a group restart
	// takes no member.
	bulk(`{"action":"start","groups":["dep"]}`)
	for _, n := range []string{"pg", "app"} {
		waitView(t, sup, n, n+" running", func(v api.View) bool { return v.Status == api.Running })
	}
	if v := viewNamed(t, sup, "app"); !v.CanRestart {
		t.Fatalf("app running with pg running: CanRestart false, want true")
	}
	time.Sleep(300 * time.Millisecond) // pg's trap is set
	stopped := make(chan error, 1)
	go func() { stopped <- sup.Stop("pg") }()
	waitView(t, sup, "pg", "stopping", func(v api.View) bool { return v.Status == api.Stopping })
	if v := viewNamed(t, sup, "app"); v.Status != api.Running || v.CanRestart || v.CanStart || !v.CanStop {
		t.Errorf("app while pg stops: %s, CanStart %v, CanStop %v, CanRestart %v; want running offering only Stop", v.Status, v.CanStart, v.CanStop, v.CanRestart)
	}
	code, out = call(http.MethodGet, "/api/state", "")
	if err := json.Unmarshal(out, &st); code != http.StatusOK || err != nil {
		t.Fatalf("state: %d %v", code, err)
	}
	if got := st.GroupActions["dep"]; got != (api.GroupActions{Stop: 1}) {
		t.Errorf("groupActions of dep while pg stops: %+v, want only a stop", got)
	}
	if code, body := call(http.MethodPost, "/api/servers/app/restart", "{}"); !busyReply(code, body) {
		t.Errorf("a restart of app while pg stops: %d %s, want 409 %s", code, body, busyBody)
	}
	if code, body := call(http.MethodPost, "/api/bulk", `{"action":"restart","groups":["dep"]}`); code != http.StatusOK || bytes.Contains(body, []byte(`"name"`)) {
		t.Errorf("a group restart of dep while pg stops: %d %s, want no target", code, body)
	}
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
}

// The daemon reports its API version in the health reply and with every
// state, and its own clients accept it.
func TestAPIVersionReported(t *testing.T) {
	t.Parallel()
	_, call := apiServer(t, &config.Config{Shell: "sh", Port: 7999, OwnEnv: true})
	for _, path := range []string{"/api/health", "/api/state"} {
		code, out := call(http.MethodGet, path, "")
		var reply struct {
			API    *int `json:"api"`
			Daemon struct {
				API *int `json:"api"`
			} `json:"daemon"`
		}
		if err := json.Unmarshal(out, &reply); code != http.StatusOK || err != nil {
			t.Fatalf("%s: %d %v", path, code, err)
		}
		got := reply.API
		if path == "/api/state" {
			got = reply.Daemon.API
		}
		if got == nil || *got != api.APIVersion {
			t.Errorf("%s reports API %v, want %d: %s", path, got, api.APIVersion, out)
		}
	}
	if err := api.CheckAPI(api.Daemon{API: api.APIVersion}); err != nil || api.MinAPI > api.APIVersion {
		t.Errorf("this daemon's API %d is refused (MinAPI %d): %v", api.APIVersion, api.MinAPI, err)
	}
	var older *api.OlderAPIError
	if err := api.CheckAPI(api.Daemon{Version: "0.12.1"}); !errors.As(err, &older) || older.Version != "0.12.1" {
		t.Errorf("a daemon without an API version: %v, want an OlderAPIError", err)
	}
}
