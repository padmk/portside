package docker

import (
	"errors"
	"fmt"
	"github.com/padmk/portside/internal/supervisor"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"

	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// inspect builds an Inspect from the engine's JSON shape.
func inspect(t *testing.T, status string, code int, oom bool, policy string) *Inspect {
	t.Helper()
	raw := map[string]any{
		"Id":         "abc",
		"Name":       "/app-db-1",
		"State":      map[string]any{"Status": status, "ExitCode": code, "OOMKilled": oom},
		"Config":     map[string]any{"Image": "postgres:17-alpine"},
		"HostConfig": map[string]any{"RestartPolicy": map[string]any{"Name": policy}},
	}
	data, _ := json.Marshal(raw)
	var in Inspect
	if err := json.Unmarshal(data, &in); err != nil {
		t.Fatal(err)
	}
	return &in
}

func TestBuildFailed(t *testing.T) {
	cases := []struct {
		name   string
		status string
		code   int
		oom    bool
		policy string
		want   bool
	}{
		{"running", "running", 0, false, "", false},
		{"clean exit", "exited", 0, false, "", false},
		{"ctrl-c", "exited", 130, false, "", false},
		{"sigterm", "exited", 143, false, "", false},
		{"error exit", "exited", 1, false, "", true},
		{"sigkill without policy", "exited", 137, false, "", true},
		{"error exit with on-failure", "exited", 1, false, "on-failure", true},
		{"stopped under unless-stopped", "exited", 137, false, "unless-stopped", false},
		{"stopped under always", "exited", 1, false, "always", false},
		{"oom under always", "exited", 137, true, "always", true},
		{"oom", "exited", 137, true, "", true},
		{"dead", "dead", 0, false, "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := build(apiContainer{ID: "abc", State: c.status}, inspect(t, c.status, c.code, c.oom, c.policy))
			if got.Failed != c.want {
				t.Errorf("Failed = %v, want %v", got.Failed, c.want)
			}
			if c.status == "exited" && (got.ExitCode == nil || *got.ExitCode != c.code) {
				t.Errorf("ExitCode = %v, want %d", got.ExitCode, c.code)
			}
		})
	}
}

func TestServers(t *testing.T) {
	c := Container{Server: "web", SharedWith: []string{"worker"}}
	if got := c.Servers(); len(got) != 2 || got[0] != "web" || got[1] != "worker" {
		t.Errorf("Servers() = %v", got)
	}
	if got := (&Container{SharedWith: []string{"x"}}).Servers(); got != nil {
		t.Errorf("a container without an owner has no servers, got %v", got)
	}
}

func TestStopSignal(t *testing.T) {
	for sig, want := range map[string]bool{"15": true, "9": true, "2": true, "3": true, "SIGTERM": true, "kill": true, "1": false, "HUP": false, "10": false, "": false} {
		if got := stopSignal(sig); got != want {
			t.Errorf("stopSignal(%q) = %v, want %v", sig, got, want)
		}
	}
}

type fakeHost struct{}

func (fakeHost) Environ() []string      { return nil }
func (fakeHost) LookPath(string) string { return "" }

// fakeEngine serves the list and inspect calls of one exited container.
func fakeEngine(t *testing.T, code int, policy string) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/containers/json":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": "abc", "Names": []string{"/app-db-1"}, "State": "exited"}})
		case "/containers/abc/json":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Id": "abc", "Name": "/app-db-1",
				"State":      map[string]any{"Status": "exited", "ExitCode": code},
				"Config":     map[string]any{"Image": "postgres:17-alpine"},
				"HostConfig": map[string]any{"RestartPolicy": map[string]any{"Name": policy}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return NewClient(Endpoint{Network: "tcp", Address: srv.Listener.Addr().String(), Host: "tcp://" + srv.Listener.Addr().String()}, nil)
}

func TestRefreshStopIntent(t *testing.T) {
	cases := []struct {
		name   string
		killed bool
		want   bool
	}{
		{"exit 137 with no stop seen", false, true},
		{"exit 137 after a stop signal", true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cl := fakeEngine(t, 137, "")
			m := NewMonitor(fakeHost{}, time.Second, func() string { return "" })
			m.client, m.status = cl, Ready
			if c.killed {
				m.killed["abc"] = true
			}
			m.refresh(context.Background(), cl)
			got, ok := m.Find("app-db-1")
			if !ok {
				t.Fatal("container not found after refresh")
			}
			if got.Failed != c.want {
				t.Errorf("Failed = %v, want %v", got.Failed, c.want)
			}
		})
	}
}

func TestBuildRestartFailureStaysFailed(t *testing.T) {
	in := inspect(t, "exited", 1, false, "unless-stopped")
	in.State.Error = "error mounting /data: no such file or directory"
	if got := build(apiContainer{ID: "abc", State: "exited"}, in); !got.Failed {
		t.Error("an exit the engine could not restart must stay failed")
	}
}

func TestPersistStopIntent(t *testing.T) {
	dir := t.TempDir()
	m := NewMonitor(fakeHost{}, time.Second, func() string { return "" })
	m.UseStateDir(dir)
	m.RecordStop("abc")
	m.RecordStop("gone")
	restored := NewMonitor(fakeHost{}, time.Second, func() string { return "" })
	restored.UseStateDir(dir)
	cl := fakeEngine(t, 137, "")
	restored.client, restored.status = cl, Ready
	restored.refresh(context.Background(), cl)
	got, _ := restored.Find("abc")
	if got.Failed {
		t.Fatal("requested stop became a failure after restart")
	}
	if restored.killed["gone"] {
		t.Fatal("stop of a container the engine no longer lists was kept")
	}
	restored.mu.Lock()
	restored.clearStoppedLocked("abc")
	restored.mu.Unlock()
	again := NewMonitor(fakeHost{}, time.Second, func() string { return "" })
	again.UseStateDir(dir)
	if again.killed["abc"] {
		t.Fatal("cleared stop was restored")
	}
}

// A corrupt stop file does not keep the monitor from starting.
func TestCorruptStopState(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "container-stops.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := NewMonitor(fakeHost{}, time.Second, func() string { return "" })
	m.UseStateDir(dir)
	m.RecordStop("abc")
	again := NewMonitor(fakeHost{}, time.Second, func() string { return "" })
	again.UseStateDir(dir)
	if !again.killed["abc"] {
		t.Fatal("a stop recorded after a corrupt file was not saved")
	}
}

type engineHost struct{ endpoint string }

func (h engineHost) Environ() []string    { return []string{"DOCKER_HOST=" + h.endpoint} }
func (engineHost) LookPath(string) string { return "" }

func TestEventFailureBackoff(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/version":
			_, _ = io.WriteString(w, `{"Version":"test"}`)
		case "/events":
			calls.Add(1)
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"message":"events refused"}`)
		case "/containers/json":
			_, _ = io.WriteString(w, `[]`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	m := NewMonitor(engineHost{endpoint: "tcp://" + srv.Listener.Addr().String()}, time.Second, func() string { return "" })
	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	m.Run(ctx)
	if got := calls.Load(); got != 2 {
		t.Fatalf("events requests = %d, want 2 with exponential backoff", got)
	}
	if st := m.Snapshot(); st.Status != Unavailable || !strings.Contains(st.Error, "events refused") {
		t.Fatalf("event error not surfaced: %+v", st)
	}
}

func TestComposeArguments(t *testing.T) {
	c := Container{Project: "demo", Service: "api", WorkingDir: "/work/infra", configFiles: []string{"/work/infra/compose.yaml"}, envFiles: []string{"/work/.env"}}
	prefix := []string{"compose", "--project-name", "demo", "--project-directory", "/work/infra", "--file", "/work/infra/compose.yaml", "--env-file", "/work/.env"}
	for kind, suffix := range map[string][]string{
		JobRecreate: {"up", "--detach", "--no-deps", "--force-recreate", "api"},
		JobRebuild:  {"up", "--detach", "--no-deps", "--force-recreate", "--build", "api"},
		JobPull:     {"up", "--detach", "--no-deps", "--force-recreate", "--pull", "always", "api"},
		"start":     {"--profile", "*", "start"}, "stop": {"--profile", "*", "stop"}, "down": {"--profile", "*", "down"},
	} {
		if got := composeArgs(c, kind); !slices.Equal(got, append(slices.Clone(prefix), suffix...)) {
			t.Errorf("%s: %v", kind, got)
		}
	}
}

func TestBuildableServices(t *testing.T) {
	for image, want := range map[string]bool{"demo-api": true, "demo-api:latest": true, "postgres:17-alpine": false, "demo_api": true} {
		in := inspect(t, "running", 0, false, "")
		in.Config.Image = image
		in.Config.Labels = map[string]string{labelProject: "demo", labelService: "api", labelWorkingDir: "/work"}
		if got := build(apiContainer{}, in); got.Buildable != want {
			t.Errorf("%s Buildable = %v", image, got.Buildable)
		}
	}
}

func TestJobWaitKeepsFailureOutput(t *testing.T) {
	m := NewMonitor(fakeHost{}, time.Second, func() string { return "" })
	j := &Job{running: true, started: time.Now(), logs: supervisor.NewMemoryLog(), done: make(chan struct{})}
	for i := range 150 {
		fmt.Fprintf(j.logs, "output %d\n", i)
	}
	m.finish("demo", j, errors.New("compose failed"))
	m.jobs["demo"] = &Job{running: true, done: make(chan struct{})}
	result, err := j.Wait(context.Background())
	if err != nil || result.Error != "compose failed" || result.Running {
		t.Fatalf("result = %+v, error = %v", result, err)
	}
	if strings.Contains(result.Output, "output 0\n") || !strings.Contains(result.Output, "output 149") || !strings.Contains(result.Output, "compose failed") {
		t.Fatalf("unexpected output tail: %s", result.Output)
	}
}

func TestCustomBuiltImageLabels(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/images/sha256:built/json" {
			t.Errorf("unexpected image path: %s", r.URL.Path)
		}
		_, _ = io.WriteString(w, `{"Config":{"Labels":{"com.docker.compose.project":"demo","com.docker.compose.service":"api"}}}`)
	}))
	defer srv.Close()
	cl := NewClient(Endpoint{Network: "tcp", Address: srv.Listener.Addr().String()}, nil)
	in := inspect(t, "running", 0, false, "")
	in.ImageID = "sha256:built"
	in.Config.Labels = map[string]string{labelProject: "demo", labelService: "api"}
	if !cl.builtImage(context.Background(), in) {
		t.Fatal("custom-tagged compose image was not recognized")
	}
	in.Config.Labels[labelService] = "other"
	if cl.builtImage(context.Background(), in) {
		t.Fatal("image built for another service was recognized")
	}
}

// Bindings of one host port on several addresses become one port with the
// widest address, so 127.0.0.1 listed first does not hide 0.0.0.0.
func TestBuildMergesPortBindings(t *testing.T) {
	in := inspect(t, "running", 0, false, "")
	type bind = struct{ HostIP, HostPort string }
	in.NetworkSettings.Ports = map[string][]bind{
		"5432/tcp": {{"127.0.0.1", "5432"}, {"0.0.0.0", "5432"}, {"::", "5432"}},
		"6379/tcp": {{"127.0.0.1", "6379"}, {"::1", "6379"}},
		"80/tcp":   {{"100.64.0.7", "8080"}, {"127.0.0.1", "8080"}},
	}
	got := build(apiContainer{ID: "abc", State: "running"}, in).Ports
	want := []Port{
		{Private: 5432, Public: 5432, Proto: "tcp", IP: "0.0.0.0"},
		{Private: 6379, Public: 6379, Proto: "tcp", IP: "127.0.0.1"},
		{Private: 80, Public: 8080, Proto: "tcp", IP: "100.64.0.7"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("ports = %+v, want %+v", got, want)
	}
}

// An upgrade in place is refused, naming the container, while a compose
// job runs; once held, no job begins until the hold is released.
func TestHoldJobsForAnUpgrade(t *testing.T) {
	m := NewMonitor(fakeHost{}, time.Second, func() string { return "" })
	m.jobs["demo-db-1"] = &Job{running: true, done: make(chan struct{})}
	if _, err := m.HoldJobs(); err == nil || !strings.Contains(err.Error(), "a compose job runs for demo-db-1") {
		t.Fatalf("hold during a job: %v", err)
	}
	m.jobs["demo-db-1"].running = false
	release, err := m.HoldJobs()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.HoldJobs(); err == nil || err.Error() != errUpgrading {
		t.Fatalf("a second hold: %v", err)
	}
	release()
	release, err = m.HoldJobs()
	if err != nil {
		t.Fatalf("hold after the release: %v", err)
	}
	release()
}
