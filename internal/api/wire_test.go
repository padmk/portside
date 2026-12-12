package api

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/discover"
	"github.com/padmk/portside/internal/ports"
	"github.com/padmk/portside/internal/remote"
)

// wireGolden is the JSON each shape encoded to when the server and the
// supervisor declared them, so a changed field, tag or order shows here.
var wireGolden = map[string]string{
	"View0":             `{"name":"","dir":"","dirDisplay":"","cmd":"","port":0,"status":"","restartPending":false,"listening":false,"enabled":false,"restart":"","cpu":0,"mem":0,"hasIcon":false,"tail":null,"wanted":false,"display":"","hasProcess":false,"isUp":false,"canStart":true,"canStop":false,"canRestart":false,"heldWhileRetrying":false}`,
	"View":              `{"name":"web","group":"g","dir":"/w","dirDisplay":"~/w","cmd":"npm run dev","port":3000,"portAuto":true,"url":"http://127.0.0.1:3000","alias":"http://web.localhost:7878","status":"running","unready":true,"oneshot":true,"done":true,"schedule":"* * * * *","nextRun":"2026-12-08T10:00:00Z","lastRun":"2026-12-08T10:00:00Z","watch":["*.go"],"note":"n","pid":7,"startedAt":"2026-12-08T10:00:00Z","readyAt":"2026-12-08T10:00:00Z","exitedAt":"2026-12-08T10:00:00Z","exitCode":3,"restartPending":true,"startFollows":true,"listenPorts":[1],"listening":true,"external":{"port":3000,"pid":42,"command":"node","cwd":"/w","addresses":["*"],"start":"tok"},"stale":true,"removed":true,"enabled":true,"dependsOn":["db"],"restart":"always","restarts":2,"cpu":1.5,"mem":9,"cpuHistory":[1],"memHistory":[2],"hasIcon":true,"tail":["x"],"wanted":true,"tool":"direnv","temporary":true,"origin":"o","worktree":"/wt","forwardedFrom":"box","exposure":"network","networkWarning":true,"lan":true,"kind":"vite","display":"unready","hasProcess":true,"isUp":true,"canStart":false,"canStop":true,"canRestart":false,"heldWhileRetrying":false}`,
	"ViewP":             `{"name":"web","group":"g","dir":"/w","dirDisplay":"~/w","cmd":"npm run dev","port":3000,"portAuto":true,"url":"http://127.0.0.1:3000","alias":"http://web.localhost:7878","status":"running","unready":true,"oneshot":true,"done":true,"schedule":"* * * * *","nextRun":"2026-12-08T10:00:00Z","lastRun":"2026-12-08T10:00:00Z","watch":["*.go"],"note":"n","pid":7,"startedAt":"2026-12-08T10:00:00Z","readyAt":"2026-12-08T10:00:00Z","exitedAt":"2026-12-08T10:00:00Z","exitCode":3,"restartPending":true,"startFollows":true,"listenPorts":[1],"listening":true,"external":{"port":3000,"pid":42,"command":"node","cwd":"/w","addresses":["*"],"start":"tok"},"stale":true,"removed":true,"enabled":true,"dependsOn":["db"],"restart":"always","restarts":2,"cpu":1.5,"mem":9,"cpuHistory":[1],"memHistory":[2],"hasIcon":true,"tail":["x"],"wanted":true,"tool":"direnv","temporary":true,"origin":"o","worktree":"/wt","forwardedFrom":"box","exposure":"network","networkWarning":true,"lan":true,"kind":"vite","display":"unready","hasProcess":true,"isUp":true,"canStart":false,"canStop":true,"canRestart":false,"heldWhileRetrying":false}`,
	"GroupActions":      `{"":{"start":0,"stop":0,"restart":0},"g":{"start":0,"stop":1,"restart":0}}`,
	"Health0":           `{"app":"","name":"","version":"","api":0,"pid":0,"port":0,"startedAt":"0001-01-01T00:00:00Z","sampleIntervalMs":0,"idleSampleIntervalMs":0}`,
	"Health":            `{"app":"a","name":"N","version":"1","api":4,"pid":1,"port":2,"startedAt":"2026-12-08T10:00:00Z","sampleIntervalMs":3,"idleSampleIntervalMs":4}`,
	"ConfigInfo0":       `{"path":"","pathDisplay":"","root":"","stateDir":"","revision":"","notify":false}`,
	"ConfigInfo":        `{"path":"p","pathDisplay":"pd","root":"r","error":"e","warnings":["w"],"stateDir":"s","revision":"v","notify":true}`,
	"State0":            `{"daemon":{"app":"","name":"","version":"","api":0,"pid":0,"port":0,"startedAt":"0001-01-01T00:00:00Z","sampleIntervalMs":0,"idleSampleIntervalMs":0},"config":{"path":"","pathDisplay":"","root":"","stateDir":"","revision":"","notify":false},"servers":null,"groups":null,"groupActions":null,"docker":{"status":"","engine":"","containers":null},"remote":null}`,
	"State":             `{"warnings":["w"],"daemon":{"app":"a","name":"N","version":"1","api":4,"pid":1,"port":2,"startedAt":"2026-12-08T10:00:00Z","sampleIntervalMs":3,"idleSampleIntervalMs":4},"config":{"path":"p","pathDisplay":"pd","root":"r","error":"e","warnings":["w"],"stateDir":"s","revision":"v","notify":true},"servers":[{"name":"web","group":"g","dir":"/w","dirDisplay":"~/w","cmd":"npm run dev","port":3000,"portAuto":true,"url":"http://127.0.0.1:3000","alias":"http://web.localhost:7878","status":"running","unready":true,"oneshot":true,"done":true,"schedule":"* * * * *","nextRun":"2026-12-08T10:00:00Z","lastRun":"2026-12-08T10:00:00Z","watch":["*.go"],"note":"n","pid":7,"startedAt":"2026-12-08T10:00:00Z","readyAt":"2026-12-08T10:00:00Z","exitedAt":"2026-12-08T10:00:00Z","exitCode":3,"restartPending":true,"startFollows":true,"listenPorts":[1],"listening":true,"external":{"port":3000,"pid":42,"command":"node","cwd":"/w","addresses":["*"],"start":"tok"},"stale":true,"removed":true,"enabled":true,"dependsOn":["db"],"restart":"always","restarts":2,"cpu":1.5,"mem":9,"cpuHistory":[1],"memHistory":[2],"hasIcon":true,"tail":["x"],"wanted":true,"tool":"direnv","temporary":true,"origin":"o","worktree":"/wt","forwardedFrom":"box","exposure":"network","networkWarning":true,"lan":true,"kind":"vite","display":"unready","hasProcess":true,"isUp":true,"canStart":false,"canStop":true,"canRestart":false,"heldWhileRetrying":false}],"groups":["g"],"groupActions":{"g":{"start":1,"stop":2,"restart":3}},"docker":{"status":"","engine":"","containers":null},"remote":{"peer":{"name":"","dnsName":"","label":"","os":""},"status":"s","localPort":0,"mirrors":null,"since":"0001-01-01T00:00:00Z"}}`,
	"Error0":            `{"error":""}`,
	"Error":             `{"error":"e","code":"busy","retryable":true}`,
	"bulkBody0":         `{"action":"","names":null,"servers":null,"groups":null,"all":false}`,
	"bulkBody":          `{"action":"a","names":["n"],"servers":["s"],"groups":[""],"all":true,"wait":true,"timeout":"1s"}`,
	"BulkResult0":       `{"name":""}`,
	"BulkResult":        `{"name":"n","error":"e","code":"busy","retryable":true,"server":{"name":"web","group":"g","dir":"/w","dirDisplay":"~/w","cmd":"npm run dev","port":3000,"portAuto":true,"url":"http://127.0.0.1:3000","alias":"http://web.localhost:7878","status":"running","unready":true,"oneshot":true,"done":true,"schedule":"* * * * *","nextRun":"2026-12-08T10:00:00Z","lastRun":"2026-12-08T10:00:00Z","watch":["*.go"],"note":"n","pid":7,"startedAt":"2026-12-08T10:00:00Z","readyAt":"2026-12-08T10:00:00Z","exitedAt":"2026-12-08T10:00:00Z","exitCode":3,"restartPending":true,"startFollows":true,"listenPorts":[1],"listening":true,"external":{"port":3000,"pid":42,"command":"node","cwd":"/w","addresses":["*"],"start":"tok"},"stale":true,"removed":true,"enabled":true,"dependsOn":["db"],"restart":"always","restarts":2,"cpu":1.5,"mem":9,"cpuHistory":[1],"memHistory":[2],"hasIcon":true,"tail":["x"],"wanted":true,"tool":"direnv","temporary":true,"origin":"o","worktree":"/wt","forwardedFrom":"box","exposure":"network","networkWarning":true,"lan":true,"kind":"vite","display":"unready","hasProcess":true,"isUp":true,"canStart":false,"canStop":true,"canRestart":false,"heldWhileRetrying":false}}`,
	"bulkReply":         `{"results":[{"name":"n"}]}`,
	"bulkReply0":        `{"results":null}`,
	"startRefusal":      `{"error":"e","server":{"name":"v","dir":"","dirDisplay":"","cmd":"","port":0,"status":"","restartPending":false,"listening":false,"enabled":false,"restart":"","cpu":0,"mem":0,"hasIcon":false,"tail":null,"wanted":false,"display":"","hasProcess":false,"isUp":false,"canStart":true,"canStop":false,"canRestart":false,"heldWhileRetrying":false}}`,
	"actionBody0":       `{}`,
	"actionBody":        `{"timeout":"1s"}`,
	"ensureBody0":       `{"timeout":""}`,
	"ensureBody":        `{"timeout":"1s","dir":"d"}`,
	"ListenerView0":     `{"port":0,"pid":0,"command":"","managed":false}`,
	"ListenerView":      `{"port":3000,"pid":42,"command":"node","cwd":"/w","addresses":["*"],"start":"tok","cwdDisplay":"c","server":"s","managed":true,"via":"containers","protected":"p","container":{"name":"n","service":"s","server":"v"}}`,
	"listeners":         `{"listeners":[{"port":3000,"pid":42,"command":"node","cwd":"/w","addresses":["*"],"start":"tok","cwdDisplay":"c","server":"s","managed":true,"via":"containers","protected":"p","container":{"name":"n","service":"s","server":"v"}}]}`,
	"listeners0":        `{"listeners":null}`,
	"DiscoverResult0":   `{"name":"","dir":"","cmd":"","kind":"","dirDisplay":"","dirConfig":""}`,
	"DiscoverResult":    `{"name":"n","dir":"d","cmd":"c","kind":"k","port":1,"dirDisplay":"dd","dirConfig":"dc"}`,
	"suggestions":       `{"root":"r","suggestions":[{"name":"n","dir":"d","cmd":"c","kind":"k","port":1,"dirDisplay":"dd","dirConfig":"dc"}]}`,
	"freePort":          `{"port":5}`,
	"KillRequest0":      `{"port":0,"pid":0,"start":"","force":false}`,
	"KillRequest":       `{"port":1,"pid":2,"start":"s","force":true}`,
	"KillReply0":        `{"code":""}`,
	"KillReplyRetry":    `{"code":"busy","error":"e","retryable":true}`,
	"KillReply":         `{"code":"port_busy","error":"e","holder":{"port":3000,"pid":42,"command":"node","cwd":"/w","addresses":["*"],"start":"tok"}}`,
	"RemoteOverview0":   `{"share":{"enabled":false,"active":false,"devices":null},"connection":null}`,
	"peersView0":        `{"tailnet":{"available":false},"peers":null,"prompt":""}`,
	"peersView":         `{"tailnet":{"available":false},"peers":null,"prompt":"p"}`,
	"agentsView0":       `{"items":null,"prompt":""}`,
	"agentsView":        `{"items":null,"prompt":"p"}`,
	"Hello0":            `{"app":"","version":"","paired":false}`,
	"Hello":             `{"app":"a","version":"v","paired":true,"servers":{"total":1,"running":2}}`,
	"TermMsg0":          `{"t":""}`,
	"TermMsg":           `{"t":"r","d":"d","c":1,"r":2}`,
	"TermStatus0":       `{"t":"","d":""}`,
	"TermStatus":        `{"t":"run","d":"r1"}`,
	"ContainerDetails0": `{"name":"","id":"","image":"","command":"","created":"0001-01-01T00:00:00Z","env":null,"mounts":null,"networks":null}`,
	"ContainerDetails":  `{"name":"n","id":"i","image":"im","command":"c","created":"2026-12-08T10:00:00Z","restartPolicy":"always","health":{"status":"s","failingStreak":1,"output":"o","exitCode":2},"error":"e","env":[{"key":"k","value":"v"}],"mounts":[{"type":"t","name":"n","source":"s","destination":"d","readOnly":true}],"networks":[{"name":"n","ip":"i","aliases":["a"]}],"configFiles":["f"],"labels":{"a":"b"}}`,
	"settingsView0":     `{"values":{"root":"","port":0,"path":null,"env":null,"restore":false,"notify":false,"stopTimeout":"","shell":"","dockerStart":"","onCrash":"","onUnready":"","onRecover":"","unreadyAfter":"","memoryLimit":"","loginEnv":false,"umask":""},"defaults":{"root":"","port":0,"path":null,"env":null,"restore":false,"notify":false,"stopTimeout":"","shell":"","dockerStart":"","onCrash":"","onUnready":"","onRecover":"","unreadyAfter":"","memoryLimit":"","loginEnv":false,"umask":""},"revision":""}`,
	"settingsView":      `{"values":{"root":"","port":0,"path":null,"env":null,"restore":false,"notify":false,"stopTimeout":"","shell":"","dockerStart":"","onCrash":"","onUnready":"","onRecover":"","unreadyAfter":"","memoryLimit":"","loginEnv":false,"umask":""},"defaults":{"root":"","port":0,"path":null,"env":null,"restore":false,"notify":false,"stopTimeout":"","shell":"","dockerStart":"","onCrash":"","onUnready":"","onRecover":"","unreadyAfter":"","memoryLimit":"","loginEnv":false,"umask":""},"revision":"r"}`,
	"configDoc":         `{"path":"p","revision":"r","text":"t"}`,
	"authLink":          `{"dashboard":"d","url":"u"}`,
	"openBody0":         `{"target":""}`,
	"openBody":          `{"target":"t","name":"n"}`,
}

// TestWireFormat encodes every shape, empty and with each field set, and
// compares it with the format clients were built against.
func TestWireFormat(t *testing.T) {
	at := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	code := 3
	lst := ports.Listener{Port: 3000, PID: 42, Command: "node", Cwd: "/w", Addresses: []string{"*"}, Start: "tok"}
	full := View{Name: "web", Group: "g", Dir: "/w", DirDisplay: "~/w", Cmd: "npm run dev", Port: 3000, PortAuto: true, URL: "http://127.0.0.1:3000", Alias: "http://web.localhost:7878",
		Status: Running, Unready: true, Oneshot: true, Done: true, Schedule: "* * * * *", NextRun: &at, LastRun: &at, Watch: []string{"*.go"}, Note: "n", PID: 7,
		StartedAt: &at, ReadyAt: &at, ExitedAt: &at, ExitCode: &code, RestartPending: true, StartFollows: true, ListenPorts: []int{1}, Listening: true, External: &lst,
		Stale: true, Removed: true, Enabled: true, DependsOn: []string{"db"}, Restart: "always", Restarts: 2, CPU: 1.5, Mem: 9, CPUHistory: []float64{1}, MemHistory: []int64{2},
		HasIcon: true, Tail: []string{"x"}, Wanted: true, Tool: "direnv", Temporary: true, Origin: "o", Worktree: "/wt", ForwardedFrom: "box", Exposure: ports.Exposure("network"), NetworkWarning: true, LAN: true, Kind: "vite"}
	h := Daemon{App: "a", Name: "N", Version: "1", API: 4, PID: 1, Port: 2, StartedAt: at, SampleIntervalMs: 3, IdleSampleIntervalMs: 4}
	ci := ConfigInfo{Path: "p", PathDisplay: "pd", Root: "r", Error: "e", Warnings: []string{"w"}, StateDir: "s", Revision: "v", Notify: true}
	lv := ListenerView{Listener: lst, CwdDisplay: "c", Server: "s", Managed: true, Via: "containers", Protected: "p", Container: &ContainerRef{Name: "n", Service: "s", Server: "v"}}
	dr := DiscoverResult{Suggestion: discover.Suggestion{Name: "n", Dir: "d", Cmd: "c", Kind: "k", Port: 1}, DirDisplay: "dd", DirConfig: "dc"}
	items := []struct {
		name string
		v    any
	}{
		{"View0", View{}}, {"View", full}, {"ViewP", &full},
		{"GroupActions", GroupActionsOf([]View{full, {Name: "b"}})},
		{"Health0", Daemon{}}, {"Health", h},
		{"ConfigInfo0", ConfigInfo{}}, {"ConfigInfo", ci},
		{"State0", State{}}, {"State", State{Warnings: []string{"w"}, Daemon: h, Config: ci, Servers: []View{full}, Groups: []string{"g"}, GroupActions: map[string]GroupActions{"g": {Start: 1, Stop: 2, Restart: 3}}, Remote: &remote.Info{Status: "s"}}},
		{"Error0", Error{}}, {"Error", Error{Error: "e", Code: "busy", Retryable: true}},
		{"bulkBody0", BulkRequest{}}, {"bulkBody", BulkRequest{Action: "a", Names: []string{"n"}, Servers: []string{"s"}, Groups: []string{""}, All: true, Wait: true, Timeout: "1s"}},
		{"BulkResult0", BulkResult{}}, {"BulkResult", BulkResult{Name: "n", Error: "e", Code: "busy", Retryable: true, Server: &full}},
		{"bulkReply", BulkReply{Results: []BulkResult{{Name: "n"}}}}, {"bulkReply0", BulkReply{}},
		{"startRefusal", StartRefusal{Error: "e", Server: &View{Name: "v"}}},
		{"actionBody0", ActionRequest{}}, {"actionBody", ActionRequest{Timeout: "1s"}},
		{"ensureBody0", EnsureRequest{}}, {"ensureBody", EnsureRequest{Timeout: "1s", Dir: "d"}},
		{"ListenerView0", ListenerView{}}, {"ListenerView", lv},
		{"listeners", Listeners{Listeners: []ListenerView{lv}}}, {"listeners0", Listeners{}},
		{"DiscoverResult0", DiscoverResult{}}, {"DiscoverResult", dr},
		{"suggestions", Suggestions{Root: "r", Suggestions: []DiscoverResult{dr}}},
		{"freePort", FreePort{Port: 5}},
		{"KillRequest0", KillRequest{}}, {"KillRequest", KillRequest{Port: 1, PID: 2, Start: "s", Force: true}},
		{"KillReply0", KillReply{}}, {"KillReply", KillReply{Code: KillBusy, Error: "e", Holder: &lst}}, {"KillReplyRetry", KillReply{Code: KillRetry, Error: "e", Retryable: true}},
		{"RemoteOverview0", RemoteOverview{}},
		{"peersView0", Peers{}}, {"peersView", Peers{Prompt: "p"}},
		{"agentsView0", Agents{}}, {"agentsView", Agents{Prompt: "p"}},
		{"Hello0", Hello{}}, {"Hello", Hello{App: "a", Version: "v", Paired: true, Servers: &remote.Counts{Total: 1, Running: 2}}},
		{"TermMsg0", TermMsg{}}, {"TermMsg", TermMsg{T: "r", D: "d", Cols: 1, Rows: 2}},
		{"TermStatus0", TermStatus{}}, {"TermStatus", TermStatus{T: "run", D: "r1"}},
		{"ContainerDetails0", ContainerDetails{}},
		{"ContainerDetails", ContainerDetails{Name: "n", ID: "i", Image: "im", Command: "c", Created: at, RestartPolicy: "always", Health: &HealthDetails{Status: "s", FailingStreak: 1, Output: "o", ExitCode: 2},
			Error: "e", Env: []EnvVar{{Key: "k", Value: "v"}}, Mounts: []MountView{{Type: "t", Name: "n", Source: "s", Destination: "d", ReadOnly: true}}, Networks: []NetworkView{{Name: "n", IP: "i", Aliases: []string{"a"}}}, ConfigFiles: []string{"f"}, Labels: map[string]string{"a": "b"}}},
		{"settingsView0", SettingsView{}}, {"settingsView", SettingsView{Values: config.Settings{}, Revision: "r"}},
		{"configDoc", ConfigDoc{Path: "p", Revision: "r", Text: "t"}},
		{"authLink", AuthLink{Dashboard: "d", URL: "u"}},
		{"openBody0", OpenRequest{}}, {"openBody", OpenRequest{Target: "t", Name: "n"}},
	}
	for _, it := range items {
		b, err := json.Marshal(it.v)
		if err != nil {
			t.Fatal(it.name, err)
		}
		if string(b) != wireGolden[it.name] {
			t.Errorf("%s encodes as\n%s\nwant\n%s", it.name, b, wireGolden[it.name])
		}
	}
}
