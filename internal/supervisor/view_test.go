package supervisor

import (
	"encoding/json"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/logbuf"
	"github.com/padmk/portside/internal/ports"
	"github.com/padmk/portside/internal/supervisor/loop"
	"github.com/padmk/portside/internal/supervisor/runview"
)

func TestViewHealth(t *testing.T) {
	tests := []struct {
		name string
		view View
		want Health
	}{
		{"running", View{Status: Running, Wanted: true, Restart: config.RestartNo}, Health{Expected: true, Ready: true}},
		{"crashed", View{Status: Crashed, Note: "exited with code 1", Restart: config.RestartNo}, Health{Expected: true, Reason: "exited with code 1"}},
		{"crashed without a note", View{Status: Crashed, Restart: config.RestartOnFailure}, Health{Expected: true, Reason: "crashed"}},
		{"crashed, restart pending", View{Status: Crashed, Wanted: true, RestartPending: true, Note: "exited with code 1, restart 1 of 5 in 2s", Restart: config.RestartOnFailure}, Health{Expected: true, Reason: "exited with code 1, restart 1 of 5 in 2s"}},
		{"exited, always gave up", View{Status: Exited, Note: "exited on its own", Restart: config.RestartAlways}, Health{Expected: true, Reason: "exited on its own"}},
		{"exited cleanly, restart no", View{Status: Exited, Note: "exited on its own", Restart: config.RestartNo}, Health{}},
		{"exited cleanly, on-failure", View{Status: Exited, Note: "exited on its own", Restart: config.RestartOnFailure}, Health{}},
		{"starting", View{Status: Starting, Wanted: true, Restart: config.RestartNo}, Health{Expected: true, Reason: "starting"}},
		{"blocked", View{Status: Blocked, Wanted: true, Note: "port 3000 is in use", Restart: config.RestartNo}, Health{Expected: true, Reason: "port 3000 is in use"}},
		{"running but no longer answering", View{Status: Running, Wanted: true, Unready: true, Note: "health /health answers 503", Restart: config.RestartNo}, Health{Expected: true, Reason: "health /health answers 503"}},
		{"stopped by the user", View{Status: Stopped, Restart: config.RestartAlways}, Health{}},
		{"disabled, never started", View{Status: Stopped, Restart: config.RestartNo}, Health{}},
		{"temporary copy crashed", View{Status: Crashed, Temporary: true, Note: "exited with code 2", Restart: config.RestartNo}, Health{Expected: true, Reason: "exited with code 2"}},
		{"task done", View{Status: Exited, Oneshot: true, Done: true, Note: "done", Restart: config.RestartNo}, Health{Ready: true}},
		{"task running", View{Status: Starting, Oneshot: true, Wanted: true, PID: 4242, Restart: config.RestartNo}, Health{Expected: true, Ready: true}},
		{"task waiting for a dependency", View{Status: Starting, Oneshot: true, Wanted: true, Note: "waiting for db", Restart: config.RestartNo}, Health{Expected: true, Reason: "waiting for db"}},
		{"task failed", View{Status: Crashed, Oneshot: true, Note: "exited with code 1", Restart: config.RestartOnFailure}, Health{Expected: true, Reason: "exited with code 1"}},
		{"temporary copy running", View{Status: Running, Temporary: true, Wanted: true, Restart: config.RestartNo}, Health{Expected: true, Ready: true}},
	}
	// A monitor naming a running task asks whether it is done.
	running := View{Status: Starting, Oneshot: true, Wanted: true, PID: 4242, Restart: config.RestartNo}
	if h := running.Health(true); !h.Degraded() || h.Reason != "starting" {
		t.Errorf("required running task: %+v", h)
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.view.Health(false)
			if got != tt.want {
				t.Errorf("Health() = %+v, want %+v", got, tt.want)
			}
			if got.Degraded() != (tt.want.Expected && !tt.want.Ready) {
				t.Errorf("Degraded() = %v", got.Degraded())
			}
		})
	}
}

func TestViewHealthRequired(t *testing.T) {
	stopped := View{Status: Stopped, Restart: config.RestartNo}
	if got, want := stopped.Health(true), (Health{Expected: true, Reason: "stopped"}); got != want {
		t.Errorf("required and stopped: %+v, want %+v", got, want)
	}
	done := View{Status: Exited, Oneshot: true, Done: true, Restart: config.RestartNo}
	if got := done.Health(true); !got.Expected || got.Degraded() {
		t.Errorf("required and done: %+v", got)
	}
	running := View{Status: Running, Restart: config.RestartNo}
	if got := running.Health(true); got.Degraded() {
		t.Errorf("required and running: %+v", got)
	}
}

func TestGroupTargets(t *testing.T) {
	members := []View{
		{Name: "web", Enabled: true, Status: Running},
		{Name: "worker", Enabled: false, Status: Stopped},
		{Name: "api", Enabled: true, Status: Stopped},
		{Name: "migrate", Enabled: true, Status: Exited, Oneshot: true, Done: true},
		{Name: "queue", Enabled: true, Status: Crashed, RestartPending: true},
		{Name: "cron", Enabled: true, Status: Crashed},
		{Name: "db", Enabled: true, Status: Stopping},
		{Name: "cache", Enabled: true, Status: Starting},
		{Name: "search", Enabled: true, Status: Starting, PID: 4242},
		{Name: "proxy", Enabled: true, Status: Stopping, PID: 4343, StartFollows: true},
	}
	names := func(vs []View) []string {
		var out []string
		for _, v := range vs {
			out = append(out, v.Name)
		}
		return out
	}
	tests := []struct {
		verb string
		want []string
	}{
		// A disabled member stays stopped; a member with a process or a
		// start under way is not started again.
		{"start", []string{"api", "migrate", "queue", "cron"}},
		// Stop and restart leave stopped, done and crashed members without
		// a pending restart alone, and a stopping one; a stop cancels the
		// start that follows a stopping member's restart.
		{"stop", []string{"web", "queue", "cache", "search", "proxy"}},
		{"restart", []string{"web", "queue", "cache", "search"}},
		{"delete", nil},
	}
	for _, tt := range tests {
		if got := names(GroupTargets(members, tt.verb)); !slices.Equal(got, tt.want) {
			t.Errorf("GroupTargets(%s) = %v, want %v", tt.verb, got, tt.want)
		}
	}
}

// TestViewRules checks every rule a view answers for each status, and that
// its JSON carries the same answers.
func TestViewRules(t *testing.T) {
	type rules struct {
		Display           Display `json:"display"`
		HasProcess        bool    `json:"hasProcess"`
		IsUp              bool    `json:"isUp"`
		CanStart          bool    `json:"canStart"`
		CanStop           bool    `json:"canStop"`
		CanRestart        bool    `json:"canRestart"`
		HeldWhileRetrying bool    `json:"heldWhileRetrying"`
	}
	holder := &ports.Listener{Port: 3000, PID: 999, Command: "node"}
	tests := []struct {
		name string
		view View
		want rules
	}{
		{"stopped", View{Status: Stopped},
			rules{Display: "stopped", CanStart: true}},
		{"stopped, port held", View{Status: Stopped, External: holder},
			rules{Display: DisplayExternal, CanStart: true}},
		{"starting, waiting for its dependencies", View{Status: Starting},
			rules{Display: "starting", CanStop: true, CanRestart: true}},
		{"starting, process launched", View{Status: Starting, PID: 4242},
			rules{Display: "starting", HasProcess: true, IsUp: true, CanStop: true, CanRestart: true}},
		{"task running", View{Status: Starting, Oneshot: true, PID: 4242},
			rules{Display: "starting", HasProcess: true, IsUp: true, CanStop: true, CanRestart: true}},
		{"running", View{Status: Running, PID: 4242},
			rules{Display: "running", HasProcess: true, IsUp: true, CanStop: true, CanRestart: true}},
		{"running, unready", View{Status: Running, PID: 4242, Unready: true},
			rules{Display: DisplayUnready, HasProcess: true, IsUp: true, CanStop: true, CanRestart: true}},
		{"stopping", View{Status: Stopping, PID: 4242},
			rules{Display: "stopping", HasProcess: true}},
		{"stopping, a start follows", View{Status: Stopping, PID: 4242, StartFollows: true},
			rules{Display: "stopping", HasProcess: true, CanStop: true}},
		{"crashed", View{Status: Crashed},
			rules{Display: "crashed", CanStart: true}},
		{"crashed, restart pending", View{Status: Crashed, RestartPending: true},
			rules{Display: "crashed", CanStart: true, CanStop: true, CanRestart: true}},
		{"crashed, restart pending, port held", View{Status: Crashed, RestartPending: true, External: holder},
			rules{Display: "crashed", CanStart: true, CanStop: true, CanRestart: true, HeldWhileRetrying: true}},
		{"exited", View{Status: Exited},
			rules{Display: "exited", CanStart: true}},
		{"exited, restart pending", View{Status: Exited, RestartPending: true},
			rules{Display: "exited", CanStart: true, CanStop: true, CanRestart: true}},
		{"task done", View{Status: Exited, Oneshot: true, Done: true},
			rules{Display: DisplayDone, CanStart: true}},
		{"blocked", View{Status: Blocked, External: holder},
			rules{Display: "blocked", CanStart: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := tt.view
			got := rules{v.Display(), v.HasProcess(), v.IsUp(), v.CanStart(), v.CanStop(), v.CanRestart(), v.HeldWhileRetrying()}
			if got != tt.want {
				t.Errorf("rules = %+v, want %+v", got, tt.want)
			}
			data, err := json.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			var sent rules
			if err := json.Unmarshal(data, &sent); err != nil {
				t.Fatal(err)
			}
			if sent != tt.want {
				t.Errorf("JSON rules = %+v, want %+v in %s", sent, tt.want, data)
			}
			var back View
			if err := json.Unmarshal(data, &back); err != nil || back.Status != v.Status || back.PID != v.PID || back.RestartPending != v.RestartPending {
				t.Errorf("view does not decode from its JSON: %+v, %v", back, err)
			}
		})
	}
	// Every rule is sent, also when false.
	data, err := json.Marshal(View{Status: Stopped})
	if err != nil {
		t.Fatal(err)
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(data, &keys); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"display", "hasProcess", "isUp", "canStart", "canStop", "canRestart", "heldWhileRetrying", "name", "status", "enabled"} {
		if _, ok := keys[k]; !ok {
			t.Errorf("JSON lacks %q: %s", k, data)
		}
	}
}

// A decoded view answers with the rules its daemon sent, also where this
// version would decide otherwise, and never derives them: a view without
// them offers nothing.
func TestDecodedViewKeepsTheDaemonsRules(t *testing.T) {
	var sent View
	// A stopping server whose daemon offers Stop without startFollows.
	if err := json.Unmarshal([]byte(`{"name":"web","status":"stopping","pid":4242,
		"display":"stopping","hasProcess":true,"isUp":false,"canStart":false,"canStop":true,"canRestart":false,"heldWhileRetrying":false}`), &sent); err != nil {
		t.Fatal(err)
	}
	if !sent.CanStop() || sent.CanRestart() || !sent.HasProcess() {
		t.Errorf("decoded rules: CanStop %v, CanRestart %v, HasProcess %v; want true, false, true", sent.CanStop(), sent.CanRestart(), sent.HasProcess())
	}
	data, err := json.Marshal(sent)
	if err != nil {
		t.Fatal(err)
	}
	var again struct {
		CanStop bool `json:"canStop"`
	}
	if err := json.Unmarshal(data, &again); err != nil || !again.CanStop {
		t.Errorf("encoded again, the view loses the daemon's canStop: %s", data)
	}

	var bare View
	if err := json.Unmarshal([]byte(`{"name":"web","status":"stopped"}`), &bare); err != nil {
		t.Fatal(err)
	}
	if bare.CanStart() || bare.Display() != "" {
		t.Errorf("a view without rules: CanStart %v, Display %q; want false, empty", bare.CanStart(), bare.Display())
	}
}

// GroupActionsOf counts, per group and for the servers without one ("")
// apart, the members each group action applies to.
func TestGroupActionsOf(t *testing.T) {
	views := []View{
		{Name: "web", Group: "shop", Enabled: true, Status: Running},
		{Name: "worker", Group: "shop", Status: Stopped},
		{Name: "api", Group: "shop", Enabled: true, Status: Crashed},
		{Name: "blog", Enabled: true, Status: Stopped},
	}
	want := map[string]GroupActions{"shop": {Start: 1, Stop: 1, Restart: 1}, "": {Start: 1}}
	if got := GroupActionsOf(views); !maps.Equal(got, want) {
		t.Errorf("GroupActionsOf = %+v, want %+v", got, want)
	}
}

func TestReplacementRunStartsWithFreshDiagnostics(t *testing.T) {
	def := config.Server{Name: "web", Port: 4802, Dir: t.TempDir()}
	cfg := &config.Config{Servers: []config.Server{def}}
	s := &Supervisor{
		recs: map[string]*rec{}, watches: map[loop.RunID]*runWatch{}, logBufs: map[string]*logbuf.LogBuffer{},
		now: time.Now,
	}
	r := s.addRecLocked(def, nil, false)
	take := func(run loop.RunID, phase loop.Phase, status loop.Status) View {
		if s.snap != nil {
			close(s.snap.changed)
		}
		s.took(&hostSnapshot{
			Applied: loop.AppliedConfig{Gen: 1, Global: cfg},
			Views:   []loop.View{{ID: "r1", Name: def.Name, Run: run, Status: status}},
			Runs:    map[loop.RunID]runInfo{run: {Server: def.Name, Phase: phase, Port: def.Port}},
			changed: make(chan struct{}),
		})
		return s.Snapshot(19000)[0]
	}
	take("first", loop.Live, loop.Running)
	now := time.Now()
	s.recordReadiness("first", watchDef{server: def.Name, port: def.Port},
		probeResult{ready: true, host: "::1"}, now, now)
	r.listenPorts, r.missingSince = []int{4803}, now
	r.exposure, r.kind = ports.Network, "vite"
	r.external = &ports.Listener{Port: def.Port, PID: 9000}
	r.cpu, r.mem = 9, 100
	r.hist.add(r.cpu, r.mem, now)
	key := "old tool"
	r.detected, r.readyAt = &key, now
	if v := take("first", loop.Live, loop.Running); v.URL != "http://[::1]:4802" || len(v.CPUHistory) != 1 || v.Kind != "vite" {
		t.Fatalf("same-run snapshot lost diagnostics: %+v", v)
	}
	v := take("second", loop.Spawning, loop.Starting)
	if v.URL != "http://127.0.0.1:4802" || v.Listening || len(v.ListenPorts) != 0 ||
		v.Exposure != "" || v.Kind != "" || v.NetworkWarning || v.External != nil ||
		v.CPU != 0 || v.Mem != 0 || len(v.CPUHistory) != 0 || len(v.MemHistory) != 0 ||
		r.detected != nil || !r.readyAt.IsZero() || !r.missingSince.IsZero() || !r.hist.at.IsZero() {
		t.Errorf("replacement inherited diagnostics: %+v", v)
	}
	s.recordReadiness("first", watchDef{server: def.Name, port: def.Port},
		probeResult{ready: true, host: "::1"}, now, now)
	if v := s.Snapshot(19000)[0]; v.URL != "http://127.0.0.1:4802" || v.Listening {
		t.Errorf("old probe changed the replacement: %+v", v)
	}
	// A late exit has no samples of the new run.
	r.cpu, r.mem, r.listening = 2, 20, true
	s.ending = true // The synthetic supervisor has no state writer.
	s.fireEffects(fired{E: runview.FireEffects{Server: def.Name}, Run: loop.Run{
		ID: "first", Record: "r1", Exit: runview.Evidence{Known: true, Code: 3},
	}})
	if v := s.Snapshot(19000)[0]; v.CPU != 2 || v.Mem != 20 || !v.Listening {
		t.Errorf("late exit lost new samples: %+v", v)
	}
	// A failed stage can supply a holder to the blocked view after release.
	holder := &ports.Listener{Port: def.Port, PID: 9001}
	r.external = holder
	if v := take("", 0, loop.Blocked); v.External != holder {
		t.Errorf("release lost the blocked port's holder: %+v", v)
	}

}
