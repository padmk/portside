package server

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/padmk/portside/internal/api"
	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/supervisor"
)

// taskConfig is a task migrate, which appends a line to $RUNS and then runs
// cmd, and a server api that depends on it.
func taskConfig(t *testing.T, cmd string) (*config.Config, func() int) {
	t.Helper()
	dir := t.TempDir()
	runs := filepath.Join(t.TempDir(), "runs")
	cfg := &config.Config{Shell: "sh", Port: 7999, Env: map[string]string{"RUNS": runs}, Servers: []config.Server{
		{Name: "migrate", Dir: dir, Enabled: true, Restart: config.RestartNo, Stop: time.Second, Oneshot: true,
			Cmd: `echo run >> "$RUNS"; ` + cmd},
		{Name: "api", Dir: dir, Enabled: true, Restart: config.RestartNo, Stop: time.Second,
			Cmd: `exec sleep 60`, DependsOn: []string{"migrate"}},
	}}
	count := func() int {
		data, _ := os.ReadFile(runs)
		return strings.Count(string(data), "run")
	}
	return cfg, count
}

// bulkWait posts a bulk action that waits for readiness, as `up --wait`
// and `restart --wait` send it, and returns each target's error.
func bulkWait(t *testing.T, call func(method, path, body string) (int, []byte), action string) map[string]string {
	t.Helper()
	code, body := call(http.MethodPost, "/api/bulk", `{"action":"`+action+`","names":["migrate","api"],"wait":true,"timeout":"30s"}`)
	if code != http.StatusOK {
		t.Fatalf("bulk %s answered %d %s", action, code, body)
	}
	var out struct {
		Results []api.BulkResult `json:"results"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	errs := map[string]string{}
	for _, r := range out.Results {
		errs[r.Name] = r.Error
	}
	if len(errs) != 2 {
		t.Fatalf("bulk %s answered for %v", action, out.Results)
	}
	return errs
}

// A start or restart that waits, of a task and a server that depends on
// it, runs the task once and answers each target for the run it admitted.
func TestBulkWaitRunsTheTaskOnceAndAnswersItsRun(t *testing.T) {
	cfg, runs := taskConfig(t, `exit 0`)
	_, call := apiServer(t, cfg)
	for i, action := range []string{"start", "restart"} {
		if errs := bulkWait(t, call, action); errs["migrate"] != "" || errs["api"] != "" {
			t.Fatalf("%s --wait: %v", action, errs)
		}
		if n := runs(); n != i+1 {
			t.Fatalf("after %s --wait the task ran %d times, want %d", action, n, i+1)
		}
	}
}

// A task that fails answers its own wait with its exit and output, and
// the dependent's with the dependency's failure; it ran once.
func TestBulkWaitAnswersTheTaskFailure(t *testing.T) {
	cfg, runs := taskConfig(t, `echo boom; exit 3`)
	_, call := apiServer(t, cfg)
	errs := bulkWait(t, call, "start")
	if e := errs["migrate"]; !strings.Contains(e, "exited with code 3") || !strings.Contains(e, "boom") {
		t.Errorf("migrate: %q, want its exit and output", e)
	}
	if e := errs["api"]; !strings.Contains(e, "dependency migrate failed: exited with code 3") {
		t.Errorf("api: %q, want the dependency's failure", e)
	}
	if n := runs(); n != 1 {
		t.Errorf("the task ran %d times, want once", n)
	}
}

// An ensure of a server that is ready answers at once, with the run it
// has: nothing is started again.
func TestEnsureReusesAReadyServerAtOnce(t *testing.T) {
	cfg := &config.Config{Shell: "sh", Port: 7999, Servers: []config.Server{{
		Name: "web", Dir: t.TempDir(), Enabled: true, Restart: config.RestartNo, Stop: time.Second,
		Cmd: `exec sleep 60`,
	}}}
	sup, call := apiServer(t, cfg)
	if code, body := call(http.MethodPost, "/api/servers/web/ensure", `{"timeout":"30s"}`); code != http.StatusOK {
		t.Fatalf("first ensure: %d %s", code, body)
	}
	pid := webPID(sup)
	began := time.Now()
	code, body := call(http.MethodPost, "/api/servers/web/ensure", `{"timeout":"30s"}`)
	if took := time.Since(began); code != http.StatusOK || took > 500*time.Millisecond {
		t.Fatalf("second ensure answered %d %s after %v, want success at once", code, body, took)
	}
	if again := webPID(sup); pid == 0 || again != pid {
		t.Fatalf("the second ensure changed the process from %d to %d", pid, again)
	}
}

// An ensure that only waits, which older clients sent after their own
// start, is refused before anything starts.
func TestEnsureRefusesWait(t *testing.T) {
	cfg := &config.Config{Shell: "sh", Port: 7999, Servers: []config.Server{{
		Name: "web", Dir: t.TempDir(), Enabled: true, Restart: config.RestartNo, Stop: time.Second,
		Cmd: `exec sleep 60`,
	}}}
	sup, call := apiServer(t, cfg)
	code, body := call(http.MethodPost, "/api/servers/web/ensure", `{"timeout":"5s","wait":true}`)
	if code != http.StatusBadRequest || !strings.Contains(string(body), "no longer takes wait") {
		t.Fatalf("ensure with wait answered %d %s, want a refusal", code, body)
	}
	if pid := webPID(sup); pid != 0 {
		t.Fatalf("the refused ensure started process %d", pid)
	}
}

// webPID is the process of the server web, 0 for none.
func webPID(sup *supervisor.Supervisor) int {
	for _, v := range sup.Snapshot(7999) {
		if v.Name == "web" {
			return v.PID
		}
	}
	return 0
}

// A bulk result names its server once: its error is the reason alone, so
// the command line's `✗ api: <reason>` does not repeat the name.
func TestBulkWaitErrorNamesTheServerOnce(t *testing.T) {
	cfg, _ := taskConfig(t, `exit 3`)
	_, call := apiServer(t, cfg)
	errs := bulkWait(t, call, "start")
	for name, e := range errs {
		if strings.HasPrefix(e, name+": ") {
			t.Errorf("%s: %q repeats the server's name", name, e)
		}
	}
	if e := errs["api"]; !strings.HasPrefix(e, "dependency migrate failed: exited with code 3") {
		t.Errorf("api: %q, want the dependency's failure", e)
	}
}

// A bulk request that waits answers each target found ready with its view,
// which is what `up --wait` prints.
func TestBulkWaitCarriesTheReadyViews(t *testing.T) {
	cfg, _ := taskConfig(t, `exit 0`)
	_, call := apiServer(t, cfg)
	code, body := call(http.MethodPost, "/api/bulk", `{"action":"start","names":["migrate","api"],"wait":true,"timeout":"30s"}`)
	if code != http.StatusOK {
		t.Fatalf("bulk start answered %d %s", code, body)
	}
	var out struct {
		Results []api.BulkResult `json:"results"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	for _, r := range out.Results {
		if r.Error != "" || r.Server == nil || r.Server.Name != r.Name {
			t.Errorf("result %+v, want %s ready with its view", r, r.Name)
		}
	}
	if len(out.Results) != 2 || !out.Results[0].Server.Oneshot {
		t.Errorf("results %+v, want migrate (a task) and api", out.Results)
	}
}
