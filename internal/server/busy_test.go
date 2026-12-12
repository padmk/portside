package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/padmk/portside/internal/api"
	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/supervisor"
)

// busyBody is the reply to a request on a server, or a daemon, in a
// transition the request cannot join.
const busyBody = `{"error":"busy, try again in a moment","code":"busy","retryable":true}`

// busyReply says code and body are the busy reply.
func busyReply(code int, body []byte) bool {
	return code == http.StatusConflict && string(bytes.TrimSpace(body)) == busyBody
}

// busyBulk says every result of a bulk reply is busy.
func busyBulk(body []byte) bool {
	var reply struct{ Results []api.BulkResult }
	if json.Unmarshal(body, &reply) != nil || len(reply.Results) == 0 {
		return false
	}
	for _, r := range reply.Results {
		if r.Error != supervisor.ErrBusy.Error() || r.Code != "busy" || !r.Retryable {
			return false
		}
	}
	return true
}

// A Start of a server that is stopping is answered busy at once, and a
// Stop of it in the same state is answered without busy once it stopped.
func TestStartOfAStoppingServerIsBusy(t *testing.T) {
	cfg := &config.Config{Shell: "sh", Port: 7999, Servers: []config.Server{{
		Name: "web", Dir: t.TempDir(), Enabled: true, Restart: config.RestartNo, Stop: 5 * time.Second,
		Cmd: `trap 'sleep 1; exit 0' INT; echo up; while :; do sleep 0.1; done`,
	}}}
	_, sup, call := newAPIServer(t, cfg, nil)
	if err := sup.Start("web", supervisor.StartOptions{}); err != nil {
		t.Fatal(err)
	}
	waitView(t, sup, "web", "running", func(v api.View) bool { return v.PID != 0 })
	time.Sleep(300 * time.Millisecond) // the trap is set
	stopped := make(chan error, 1)
	go func() { stopped <- sup.Stop("web") }()
	waitView(t, sup, "web", "stopping", func(v api.View) bool { return v.Status == api.Stopping })

	if code, body := call(http.MethodPost, "/api/servers/web/start", "{}"); !busyReply(code, body) {
		t.Fatalf("a start of a stopping server: %d %s, want 409 %s", code, body, busyBody)
	}
	if code, body := call(http.MethodPost, "/api/bulk", `{"action":"start","names":["web"]}`); code != http.StatusOK || !busyBulk(body) {
		t.Fatalf("a bulk start of a stopping server: %d %s, want each result busy", code, body)
	}
	code, body := call(http.MethodPost, "/api/servers/web/stop", "{}")
	if code != http.StatusOK || strings.Contains(string(body), "busy") {
		t.Fatalf("a stop of a stopping server: %d %s, want it answered", code, body)
	}
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	if v := viewNamed(t, sup, "web"); v.PID != 0 || v.Wanted || v.Status != api.Stopped {
		t.Fatalf("web after the busy start and the stop: %+v", v)
	}
}
