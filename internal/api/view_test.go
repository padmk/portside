package api

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/ports"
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

// TestGroupTargets: a group action takes the members whose view offers it,
// a start only the enabled ones; the daemon decides the offers (loop.View).
func TestGroupTargets(t *testing.T) {
	members := []View{
		{Name: "web", Enabled: true, Status: Running, CanStop: true, CanRestart: true},
		{Name: "worker", Status: Stopped, CanStart: true},
		{Name: "api", Enabled: true, Status: Stopped, CanStart: true},
		{Name: "queue", Enabled: true, Status: Crashed, RestartPending: true, CanStart: true, CanStop: true},
		{Name: "db", Enabled: true, Status: Stopping},
		{Name: "cache", Enabled: true, Status: Starting, CanStop: true},
		// Running, but its prerequisite stops: the daemon would answer a
		// restart busy, so it offers none.
		{Name: "app", Enabled: true, Status: Running, CanStop: true},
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
		{"start", []string{"api", "queue"}},
		{"stop", []string{"web", "queue", "cache", "app"}},
		{"restart", []string{"web"}},
		{"delete", nil},
	}
	for _, tt := range tests {
		if got := names(GroupTargets(members, tt.verb)); !slices.Equal(got, tt.want) {
			t.Errorf("GroupTargets(%s) = %v, want %v", tt.verb, got, tt.want)
		}
	}
}

// TestViewRules checks every rule a view derives for each status, and that
// its JSON carries the same answers with the offers as they were set.
func TestViewRules(t *testing.T) {
	type rules struct {
		Display           Display `json:"display"`
		HasProcess        bool    `json:"hasProcess"`
		IsUp              bool    `json:"isUp"`
		HeldWhileRetrying bool    `json:"heldWhileRetrying"`
	}
	holder := &ports.Listener{Port: 3000, PID: 999, Command: "node"}
	tests := []struct {
		name string
		view View
		want rules
	}{
		{"stopped", View{Status: Stopped},
			rules{Display: "stopped"}},
		{"stopped, port held", View{Status: Stopped, External: holder},
			rules{Display: DisplayExternal}},
		{"starting, waiting for its dependencies", View{Status: Starting},
			rules{Display: "starting"}},
		{"starting, process launched", View{Status: Starting, PID: 4242},
			rules{Display: "starting", HasProcess: true, IsUp: true}},
		{"task running", View{Status: Starting, Oneshot: true, PID: 4242},
			rules{Display: "starting", HasProcess: true, IsUp: true}},
		{"running", View{Status: Running, PID: 4242},
			rules{Display: "running", HasProcess: true, IsUp: true}},
		{"running, unready", View{Status: Running, PID: 4242, Unready: true},
			rules{Display: DisplayUnready, HasProcess: true, IsUp: true}},
		{"stopping", View{Status: Stopping, PID: 4242},
			rules{Display: "stopping", HasProcess: true}},
		{"crashed", View{Status: Crashed},
			rules{Display: "crashed"}},
		{"crashed, restart pending", View{Status: Crashed, RestartPending: true},
			rules{Display: "crashed"}},
		{"crashed, restart pending, port held", View{Status: Crashed, RestartPending: true, External: holder},
			rules{Display: "crashed", HeldWhileRetrying: true}},
		{"exited", View{Status: Exited},
			rules{Display: "exited"}},
		{"task done", View{Status: Exited, Oneshot: true, Done: true},
			rules{Display: DisplayDone}},
		{"blocked", View{Status: Blocked, External: holder},
			rules{Display: "blocked"}},
	}
	type offers struct {
		CanStart   bool `json:"canStart"`
		CanStop    bool `json:"canStop"`
		CanRestart bool `json:"canRestart"`
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := tt.view
			// Offers vary by case, so a rule that read them would show.
			want := offers{CanStart: i%2 == 0, CanStop: i%3 == 0, CanRestart: i%5 == 0}
			v.CanStart, v.CanStop, v.CanRestart = want.CanStart, want.CanStop, want.CanRestart
			got := rules{v.Display(), v.HasProcess(), v.IsUp(), v.HeldWhileRetrying()}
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
			var sentOffers offers
			if err := json.Unmarshal(data, &sentOffers); err != nil || sentOffers != want {
				t.Errorf("JSON offers = %+v, want %+v in %s", sentOffers, want, data)
			}
			var back View
			if err := json.Unmarshal(data, &back); err != nil || back.Status != v.Status || back.PID != v.PID || back.RestartPending != v.RestartPending ||
				back.CanStart != v.CanStart || back.CanStop != v.CanStop || back.CanRestart != v.CanRestart {
				t.Errorf("view does not decode from its JSON: %+v, %v", back, err)
			}
		})
	}
	// Every rule and offer is sent, also when false.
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
	// A stopping server whose daemon offers Stop.
	if err := json.Unmarshal([]byte(`{"name":"web","status":"stopping","pid":4242,
		"display":"stopping","hasProcess":true,"isUp":false,"canStart":false,"canStop":true,"canRestart":false,"heldWhileRetrying":false}`), &sent); err != nil {
		t.Fatal(err)
	}
	if !sent.CanStop || sent.CanRestart || !sent.HasProcess() {
		t.Errorf("decoded rules: CanStop %v, CanRestart %v, HasProcess %v; want true, false, true", sent.CanStop, sent.CanRestart, sent.HasProcess())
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
	if bare.CanStart || bare.Display() != "" {
		t.Errorf("a view without rules: CanStart %v, Display %q; want false, empty", bare.CanStart, bare.Display())
	}
}

// GroupActionsOf counts, per group and for the servers without one ("")
// apart, the members each group action applies to.
func TestGroupActionsOf(t *testing.T) {
	views := []View{
		{Name: "web", Group: "shop", Enabled: true, Status: Running, CanStop: true, CanRestart: true},
		{Name: "worker", Group: "shop", Status: Stopped, CanStart: true},
		{Name: "api", Group: "shop", Enabled: true, Status: Crashed, CanStart: true},
		{Name: "blog", Enabled: true, Status: Stopped, CanStart: true},
		{Name: "build", Group: "jobs", Status: Stopped, CanStart: true},
	}
	want := map[string]GroupActions{"shop": {Start: 1, Stop: 1, Restart: 1}, "": {Start: 1}, "jobs": {}}
	if got := GroupActionsOf(views); !maps.Equal(got, want) {
		t.Errorf("GroupActionsOf = %+v, want %+v", got, want)
	}
}

func TestGroupTargetNames(t *testing.T) {
	views := []View{
		{Name: "web", Group: "shop", Enabled: true, CanStart: true, DependsOn: []string{"db"}},
		{Name: "db", Group: "base", Enabled: true, CanStart: true},
		{Name: "blog", Enabled: true, CanStart: true},
		{Name: "worker", Group: "shop", CanStop: true, CanRestart: true},
		{Name: "build", Group: "jobs", CanStart: true},
		{Name: "api", Group: "shop", Enabled: true, CanStart: true, CanStop: true},
	}
	groups := []string{"", "jobs", "shop", "shop"}
	for _, tt := range []struct {
		verb string
		want []string
	}{
		{"start", []string{"web", "blog", "api"}},
		{"stop", []string{"worker", "api"}},
		{"restart", []string{"worker"}},
		{"delete", nil},
	} {
		if got, err := GroupTargetNames(views, groups, tt.verb); err != nil || !slices.Equal(got, tt.want) {
			t.Errorf("GroupTargetNames(%s) = %v, %v, want %v", tt.verb, got, err, tt.want)
		}
	}
	for _, tt := range []struct {
		groups []string
		want   string
	}{
		{[]string{"shop", "other", ""}, `unknown group "other"`},
		{[]string{"shop", "", "other"}, "no server is outside a group"},
	} {
		got, err := GroupTargetNames(views[:2], tt.groups, "start")
		if got != nil || err == nil || err.Error() != tt.want {
			t.Errorf("GroupTargetNames(%q) = %v, %v, want nil, %s", tt.groups, got, err, tt.want)
		}
	}
}

func BenchmarkGroup(b *testing.B) {
	for _, tc := range []struct{ servers, groups int }{{27, 1}, {27, 6}, {100, 20}, {300, 60}, {300, 300}} {
		groups := make([]string, tc.groups)
		for i := 1; i < len(groups); i++ {
			groups[i] = fmt.Sprintf("project-%03d", i)
		}
		views := make([]View, tc.servers)
		for i := range views {
			running := i%7 == 0
			views[i] = View{
				Name: fmt.Sprintf("server-%03d", i), Group: groups[i%len(groups)], Enabled: i%11 != 0,
				CanStart: !running, CanStop: running, CanRestart: running,
			}
		}
		b.Run(fmt.Sprintf("%d-%d", tc.servers, tc.groups), func(b *testing.B) {
			b.Run("actions", func(b *testing.B) {
				for b.Loop() {
					GroupActionsOf(views)
				}
			})
			for _, n := range slices.Compact([]int{1, len(groups)}) {
				b.Run(fmt.Sprintf("start-%d", n), func(b *testing.B) {
					for b.Loop() {
						if _, err := GroupTargetNames(views, groups[len(groups)-n:], "start"); err != nil {
							b.Fatal(err)
						}
					}
				})
			}
		})
	}
}
