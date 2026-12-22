package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/padmk/portside/internal/api"
	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/supervisor"
)

// webOn is a configuration of one server web on port.
func webOn(dir string, port int) *config.Config {
	return &config.Config{Shell: "sh", Port: 7999, OwnEnv: true, Servers: []config.Server{{
		Name: "web", Dir: dir, Enabled: true, Restart: config.RestartNo, Stop: time.Second,
		Cmd: `exec sleep 60`, Port: port,
	}}}
}

// A start's reply is built after its answer. When the run that answered is
// replaced in between (a reload moved web to another port, so its run
// restarts), the reply still shows the run that answered: its process and
// port, never the successor's. When the record itself is replaced (web
// removed and added again), the reply says so.
func TestStartReplyDescribesTheRunThatAnswered(t *testing.T) {
	dir := t.TempDir()
	first, second := freePort(t), freePort(t)
	s, sup, _ := newAPIServer(t, webOn(dir, first), nil)
	res := sup.StartTogether([]string{"web"}, supervisor.StartOptions{})[0]
	if res.Err != nil {
		t.Fatal(res.Err)
	}
	answered, ok := sup.ReplyView(res, 7999)
	if !ok || answered.PID == 0 || answered.Port != first {
		t.Fatalf("the answer's view %+v (%v), want web running on %d", answered, ok, first)
	}

	applyConfig(sup, webOn(dir, second))
	waitFor(t, "web's run on the new port", func() bool {
		v := viewNamed(t, sup, "web")
		return v.PID != 0 && v.PID != answered.PID && v.Port == second
	})
	rec := httptest.NewRecorder()
	s.replyStart(rec, res)
	var got api.View
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("reply %d %s", rec.Code, rec.Body)
	}
	if got.PID != answered.PID || got.Port != first || !strings.Contains(got.URL, ":"+strconv.Itoa(first)) {
		t.Fatalf("the reply shows pid %d on port %d (%s), want the run that answered: pid %d on %d",
			got.PID, got.Port, got.URL, answered.PID, first)
	}

	applyConfig(sup, &config.Config{Shell: "sh", Port: 7999, OwnEnv: true})
	applyConfig(sup, webOn(dir, second))
	if _, ok := sup.ReplyView(res, 7999); ok {
		t.Fatal("the reply showed a view after web's record was replaced")
	}
	rec = httptest.NewRecorder()
	s.replyStart(rec, res)
	var e api.Error
	if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil || rec.Code != http.StatusConflict ||
		e.Error != supervisor.ErrReplacedSince.Error() || !errors.Is(supervisor.ErrReplacedSince, supervisor.ErrOverridden) {
		t.Fatalf("reply after the record was replaced: %d %s", rec.Code, rec.Body)
	}
}

// waitFor polls cond until it holds or ten seconds pass.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}
