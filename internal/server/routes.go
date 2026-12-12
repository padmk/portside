package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/padmk/portside/internal/app"
	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/csp"
	"github.com/padmk/portside/internal/discover"
	"github.com/padmk/portside/internal/docker"
	"github.com/padmk/portside/internal/paths"
	"github.com/padmk/portside/internal/ports"
	"github.com/padmk/portside/internal/remote"
	"github.com/padmk/portside/internal/share"
	"github.com/padmk/portside/internal/supervisor"
)

func (s *Server) routes() {
	m := http.NewServeMux()
	m.HandleFunc("GET /api/health", s.health)
	m.HandleFunc("GET /api/session", s.session)
	m.HandleFunc("POST /api/auth/code", s.authCode)
	m.HandleFunc("GET /auth", s.signIn)
	m.HandleFunc("GET /api/state", s.state)
	m.HandleFunc("GET /api/events", s.events)

	m.HandleFunc("POST /api/servers/{name}/start", s.action("start"))
	m.HandleFunc("POST /api/servers/{name}/stop", s.action("stop"))
	m.HandleFunc("POST /api/servers/{name}/restart", s.action("restart"))
	m.HandleFunc("POST /api/servers/{name}/ensure", s.ensure)
	m.HandleFunc("POST /api/bulk", s.bulk)

	m.HandleFunc("GET /api/servers/{name}/logs", s.logs)
	m.HandleFunc("DELETE /api/servers/{name}/logs", s.clearLogs)
	m.HandleFunc("GET /api/servers/{name}/terminal", s.terminal)
	m.HandleFunc("GET /api/servers/{name}/icon", s.icon)

	m.HandleFunc("GET /api/servers/{name}/spec", s.getSpec)
	m.HandleFunc("POST /api/servers", s.createServer)
	m.HandleFunc("PUT /api/servers/{name}", s.updateServer)
	m.HandleFunc("DELETE /api/servers/{name}", s.deleteServer)
	m.HandleFunc("POST /api/servers/{name}/enabled", s.setEnabled)

	m.HandleFunc("GET /api/config", s.getConfig)
	m.HandleFunc("PUT /api/config", s.putConfig)
	m.HandleFunc("GET /api/settings", s.getSettings)
	m.HandleFunc("PUT /api/settings", s.putSettings)
	m.HandleFunc("GET /api/listeners", s.listeners)
	m.HandleFunc("POST /api/listeners/kill", s.killListener)
	m.HandleFunc("GET /api/discover", s.discover)
	m.HandleFunc("GET /api/free-port", s.freePort)
	m.HandleFunc("POST /api/open", s.open)
	m.HandleFunc("GET /api/apps", s.getApps)
	m.HandleFunc("PUT /api/apps", s.setApp)
	m.HandleFunc("POST /api/shutdown", s.shutdown)
	m.HandleFunc("POST /api/upgrade", s.upgrade)
	m.HandleFunc("GET /api/agents", s.agents)
	m.HandleFunc("POST /api/agents/apply", s.applyAgents)
	s.containerRoutes(m)
	s.remoteRoutes(m)

	m.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		fail(w, http.StatusNotFound, errors.New("no such endpoint"))
	})
	m.HandleFunc("/", s.serveUI)
	s.mux = m
}

// ── state ────────────────────────────────────────────────────────────────

// Health identifies the daemon to clients probing the port.
type Health struct {
	App     string `json:"app"`
	Name    string `json:"name"`
	Version string `json:"version"`
	// API is the API version the daemon serves (APIVersion); 0 from a
	// daemon older than API versions.
	API       int       `json:"api"`
	PID       int       `json:"pid"`
	Port      int       `json:"port"`
	StartedAt time.Time `json:"startedAt"`
	// SampleIntervalMs is the spacing of cpuHistory/memHistory samples.
	SampleIntervalMs int `json:"sampleIntervalMs"`
	// IdleSampleIntervalMs is the spacing of usage samples while no client
	// shows usage. Its presence tells events clients they may send
	// {"usage": bool} to say whether they show usage now.
	IdleSampleIntervalMs int `json:"idleSampleIntervalMs"`
}

func (s *Server) healthInfo() Health {
	return Health{App: app.ID, Name: app.Name, Version: app.Version, API: APIVersion, PID: os.Getpid(), Port: s.opt.Port, StartedAt: s.started,
		SampleIntervalMs:     int(supervisor.SampleInterval / time.Millisecond),
		IdleSampleIntervalMs: int(supervisor.IdleSampleInterval / time.Millisecond)}
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.healthInfo())
}

// State is everything the dashboard renders.
type State struct {
	Warnings []string          `json:"warnings,omitempty"`
	Daemon   Health            `json:"daemon"`
	Config   ConfigInfo        `json:"config"`
	Servers  []supervisor.View `json:"servers"`
	Groups   []string          `json:"groups"`
	// GroupActions is, for each group the servers are in ("" for those
	// without one), how many members each group action applies to, so
	// clients offer a group's actions without picking its members.
	GroupActions map[string]supervisor.GroupActions `json:"groupActions"`
	Docker       docker.State                       `json:"docker"`
	// Remote is the connection to another device, null when there is none.
	Remote *remote.Info `json:"remote"`
	// Paired lists the devices paired with this computer and whether each is
	// connected; never sent to those devices.
	Paired []share.DeviceStatus `json:"paired,omitempty"`
}

// ConfigInfo describes the loaded configuration file.
type ConfigInfo struct {
	Path        string   `json:"path"`
	PathDisplay string   `json:"pathDisplay"`
	Root        string   `json:"root"`
	Error       string   `json:"error,omitempty"`
	Warnings    []string `json:"warnings,omitempty"`
	StateDir    string   `json:"stateDir"`
	// Revision changes whenever the file's text changes.
	Revision string `json:"revision"`
	// Notify mirrors the notify setting for clients that notify themselves.
	Notify bool `json:"notify"`
}

// snapshot is the state as r's client may see it.
func (s *Server) snapshot(r *http.Request) State {
	cfg := s.sup.Config()
	views := s.sup.Snapshot(s.opt.Port)
	var paired []share.DeviceStatus
	if !fromPeer(r) {
		paired = s.opt.Share.Status().Devices
	}
	return State{
		Daemon: s.healthInfo(),
		Config: ConfigInfo{
			Path:        s.opt.ConfigPath,
			PathDisplay: paths.ShortenHome(s.opt.ConfigPath),
			Root:        paths.ShortenHome(cfg.Root),
			Error:       s.configError(),
			Warnings:    s.warnings(cfg.Warnings),
			StateDir:    paths.ShortenHome(s.opt.StateDir),
			Revision:    s.configRevision(),
			Notify:      cfg.Notify,
		},
		Servers:      views,
		Groups:       cfg.Groups(),
		GroupActions: supervisor.GroupActionsOf(views),
		Docker:       s.dockerState(views),
		Remote:       s.opt.Remote.Info(),
		Paired:       paired,
	}
}

func (s *Server) state(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.snapshot(r))
}

// events streams the full state as JSON text messages whenever it changes,
// at most four times per second.
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	defer c.CloseNow()
	if r.URL.Query().Get("notifier") == "1" {
		defer s.sup.AddDesktopClient()()
	}
	// A client shows resource usage until it says otherwise, with `usage=0`
	// in the URL or {"usage": false}; usage is sampled often only while one
	// does. The app, connected in the background, says when its panel shows it.
	usage := newUsageWatch(s.sup.WatchUsage, r.URL.Query().Get("usage") != "0")
	defer usage.close()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	go func() {
		defer cancel()
		for {
			typ, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			var msg struct {
				Usage *bool `json:"usage"`
			}
			if typ == websocket.MessageText && json.Unmarshal(data, &msg) == nil && msg.Usage != nil {
				usage.set(*msg.Usage)
			}
		}
	}()
	ch := s.sup.Subscribe()
	defer s.sup.Unsubscribe(ch)
	dch := s.opt.Docker.Subscribe()
	defer s.opt.Docker.Unsubscribe(dch)
	rch := s.opt.Remote.SubscribeInfo()
	defer s.opt.Remote.Unsubscribe(rch)
	pch := s.opt.Share.Subscribe()
	defer s.opt.Share.Unsubscribe(pch)
	send := func() error {
		data, err := json.Marshal(s.snapshot(r))
		if err != nil {
			return err
		}
		wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return c.Write(wctx, websocket.MessageText, data)
	}
	if send() != nil {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ch:
		case <-dch:
		case <-rch:
		case <-pch:
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(250 * time.Millisecond):
		}
		if send() != nil {
			return
		}
	}
}

// usageWatch keeps one events client registered with the supervisor as
// showing resource usage while it says it does.
type usageWatch struct {
	mu      sync.Mutex
	watch   func() func()
	release func() // set while registered
	closed  bool
}

func newUsageWatch(watch func() func(), on bool) *usageWatch {
	u := &usageWatch{watch: watch}
	u.set(on)
	return u
}

func (u *usageWatch) set(on bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	switch {
	case on && u.release == nil && !u.closed:
		u.release = u.watch()
	case !on && u.release != nil:
		u.release()
		u.release = nil
	}
}

// close unregisters the client for good, also against a late set.
func (u *usageWatch) close() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.closed = true
	if u.release != nil {
		u.release()
		u.release = nil
	}
}

// ── actions ──────────────────────────────────────────────────────────────

type actionBody struct {
	Takeover bool `json:"takeover"`
	// TakeoverPID limits the takeover to the process a client confirmed.
	TakeoverPID int    `json:"takeoverPid,omitempty"`
	Timeout     string `json:"timeout,omitempty"`
}

func (s *Server) action(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		var body actionBody
		if err := readJSON(r, &body); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		if _, ok := s.sup.Lookup(name); !ok {
			fail(w, http.StatusNotFound, fmt.Errorf("unknown server %q", name))
			return
		}
		wait, err := requestTimeout(body.Timeout, 0)
		if err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		opt := supervisor.StartOptions{Takeover: body.Takeover, TakeoverPID: body.TakeoverPID, Since: time.Now()}
		switch kind {
		case "start":
			err = s.sup.Start(name, opt)
		case "stop":
			err = s.sup.Dismiss(name)
		case "restart":
			err = s.sup.Restart(name, opt)
		}
		if err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		if kind == "restart" && wait > 0 {
			if err := s.sup.WaitReady(r.Context(), name, opt.Since, wait); err != nil {
				writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error(), "server": s.view(name)})
				return
			}
		}
		if v := s.view(name); v != nil {
			writeJSON(w, http.StatusOK, v)
			return
		}
		// A stopped temporary server is gone; report it as stopped.
		writeJSON(w, http.StatusOK, supervisor.View{Name: name, Status: supervisor.Stopped})
	}
}

func (s *Server) view(name string) *supervisor.View {
	for _, v := range s.sup.Snapshot(s.opt.Port) {
		if v.Name == name {
			return &v
		}
	}
	return nil
}

type ensureBody struct {
	Timeout  string `json:"timeout"`
	Takeover bool   `json:"takeover"`
	// Dir is the caller's checkout; another checkout of the same repository
	// gets a temporary copy of the server.
	Dir string `json:"dir,omitempty"`
	// Wait only waits, after a start the caller made itself (`up --wait`):
	// a task (oneshot) that already finished that run is not run again.
	Wait bool `json:"wait,omitempty"`
}

// ensure starts a server if needed and waits until it is ready. Agents use
// it to get a working URL without ever launching a duplicate.
func (s *Server) ensure(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var body ensureBody
	if err := readJSON(r, &body); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	if body.Dir != "" {
		target, err := s.sup.ForCheckout(name, body.Dir)
		if err != nil {
			status := http.StatusBadRequest
			if _, ok := s.sup.Config().Server(name); !ok {
				status = http.StatusNotFound
			}
			fail(w, status, err)
			return
		}
		name = target
	}
	timeout, err := requestTimeout(body.Timeout, supervisor.ReadyTimeout)
	if err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	// A task is run again by every start, and the wait is for that run, or
	// one already in progress; waiting only accepts the last one.
	var since time.Time
	if body.Wait {
		if _, ok := s.sup.Lookup(name); !ok {
			fail(w, http.StatusBadRequest, fmt.Errorf("unknown server %q", name))
			return
		}
	} else {
		since = time.Now()
		if err := s.sup.Start(name, supervisor.StartOptions{Takeover: body.Takeover, Since: since}); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
	}
	if err := s.sup.WaitReady(r.Context(), name, since, timeout); err != nil {
		v := s.view(name)
		writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error(), "server": v})
		return
	}
	writeJSON(w, http.StatusOK, s.view(name))
}

// bulkBody is a bulk action's request: its targets are every server
// (All), or the servers that Names and Servers name (see config.Targets)
// together with the members of Groups the action applies to
// (Supervisor.GroupTargets).
type bulkBody struct {
	Action   string   `json:"action"`
	Names    []string `json:"names"`   // each a server or a group
	Servers  []string `json:"servers"` // exact server names
	Groups   []string `json:"groups"`  // group names, "" for the servers without one
	All      bool     `json:"all"`
	Takeover bool     `json:"takeover"`
}

type bulkResult struct {
	Name  string `json:"name"`
	Error string `json:"error,omitempty"`
}

func (s *Server) bulk(w http.ResponseWriter, r *http.Request) {
	var body bulkBody
	if err := readJSON(r, &body); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	cfg := s.sup.Config()
	var names []string
	if body.All {
		for _, sv := range cfg.Servers {
			if sv.Enabled || body.Action == "stop" {
				names = append(names, sv.Name)
			}
		}
	} else {
		var err error
		if names, err = s.resolve(cfg, config.Targets{Names: body.Names, Servers: body.Servers}); err != nil {
			fail(w, http.StatusNotFound, err)
			return
		}
		if len(body.Groups) > 0 {
			members, err := s.sup.GroupTargets(body.Groups, body.Action)
			if err != nil {
				fail(w, http.StatusNotFound, err)
				return
			}
			for _, n := range members {
				if !slices.Contains(names, n) {
					names = append(names, n)
				}
			}
		}
	}
	res := make([]bulkResult, len(names))
	for i, n := range names {
		res[i].Name = n
	}
	// One request time for all, so servers depending on one task share its run.
	opt := supervisor.StartOptions{Takeover: body.Takeover, Since: time.Now()}
	parallel := func(fn func(string) error) {
		var wg sync.WaitGroup
		for i, n := range names {
			wg.Add(1)
			go func(i int, n string) {
				defer wg.Done()
				if err := fn(n); err != nil && res[i].Error == "" {
					res[i].Error = err.Error()
				}
			}(i, n)
		}
		wg.Wait()
	}
	switch body.Action {
	case "start":
		parallel(func(n string) error { return s.sup.Start(n, opt) })
	case "stop":
		parallel(s.sup.Dismiss)
	case "restart":
		for i, err := range s.sup.RestartTogether(names, opt) { //nolint:contextcheck // the stops, starts and the hooks they run outlive the request, as with Stop and Start
			if err != nil {
				res[i].Error = err.Error()
			}
		}
	default:
		fail(w, http.StatusBadRequest, fmt.Errorf("unknown action %q", body.Action))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": res})
}

// resolve expands t like Config.Resolve, and also accepts temporary
// servers by their exact name (in Names or Servers), which come after the
// configured ones.
func (s *Server) resolve(cfg *config.Config, t config.Targets) ([]string, error) {
	var temporary []string
	configured := func(names []string) []string {
		var out []string
		for _, n := range names {
			if !s.sup.IsTemporary(n) {
				out = append(out, n)
			} else if !slices.Contains(temporary, n) {
				temporary = append(temporary, n)
			}
		}
		return out
	}
	t.Names, t.Servers = configured(t.Names), configured(t.Servers)
	names, err := cfg.Resolve(t)
	if err != nil {
		return nil, err
	}
	return append(names, temporary...), nil
}

// iconTypes are the image formats served as project icons, by lowercase extension.
var iconTypes = map[string]string{
	".svg": "image/svg+xml", ".png": "image/png", ".ico": "image/x-icon",
	".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".webp": "image/webp", ".gif": "image/gif",
}

func (s *Server) icon(w http.ResponseWriter, r *http.Request) {
	sv, ok := s.sup.Lookup(r.PathValue("name"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	p := supervisor.IconPath(sv.Dir, sv.Icon)
	ctype := iconTypes[strings.ToLower(filepath.Ext(p))]
	if p == "" || ctype == "" {
		http.NotFound(w, r)
		return
	}
	data, err := os.ReadFile(p)
	if err != nil || len(data) > 2<<20 {
		http.NotFound(w, r)
		return
	}
	// Project files are untrusted: an SVG opened directly must not run script
	// on the dashboard's origin.
	w.Header().Set("Content-Security-Policy", csp.Untrusted)
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Cache-Control", "max-age=300")
	_, _ = w.Write(data)
}

// ── ports and discovery ──────────────────────────────────────────────────

// ListenerView is a listening process annotated with what Portside knows.
type ListenerView struct {
	ports.Listener
	CwdDisplay string `json:"cwdDisplay,omitempty"`
	Server     string `json:"server,omitempty"`    // configured server owning the port
	Managed    bool   `json:"managed"`             // process started by Portside
	Via        string `json:"via,omitempty"`       // "containers" when a runtime publishes a managed compose port
	Protected  string `json:"protected,omitempty"` // why it may not be killed
	// Container is the container whose published port this is.
	Container *ContainerRef `json:"container,omitempty"`
}

// ContainerRef names a container and the server it belongs to.
type ContainerRef struct {
	Name    string `json:"name"`
	Service string `json:"service,omitempty"`
	Server  string `json:"server,omitempty"`
}

func (s *Server) listeners(w http.ResponseWriter, r *http.Request) {
	cfg := s.sup.Config()
	byPort := map[int]string{}
	for _, sv := range cfg.Servers {
		if sv.Port > 0 {
			byPort[sv.Port] = sv.Name
		}
	}
	live := map[string]bool{}
	for _, v := range s.sup.Snapshot(s.opt.Port) {
		if v.PID != 0 {
			live[v.Name] = true
		}
	}
	published := map[int]*ContainerRef{}
	for _, c := range s.dockerState(nil).Containers {
		for _, p := range c.Ports {
			if p.Proto == "tcp" {
				published[p.Public] = &ContainerRef{Name: c.Name, Service: c.Service, Server: c.Server}
			}
		}
	}
	var out []ListenerView
	for _, l := range ports.List(r.Context()) {
		v := ListenerView{Listener: l, CwdDisplay: paths.ShortenHome(l.Cwd), Server: byPort[l.Port]}
		if supervisor.IsContainerRuntime(l.Command) {
			v.Container = published[l.Port]
		}
		if l.PID == os.Getpid() {
			v.Server = app.ID
			v.Managed = true
			v.Protected = "this is " + app.Name + " itself"
		} else if name, ok := s.sup.IsManagedPID(l.PID); ok {
			v.Managed = true
			v.Server = name
		} else if sv, ok := cfg.Server(v.Server); ok && live[sv.Name] && config.IsComposeCommand(sv.Cmd) && supervisor.IsContainerRuntime(l.Command) {
			// A running compose stack: the runtime publishes its containers' ports.
			v.Managed = true
			v.Via = "containers"
			v.Protected = s.sup.Killable(l)
		} else {
			v.Protected = s.sup.Killable(l)
		}
		out = append(out, v)
	}
	writeJSON(w, http.StatusOK, map[string]any{"listeners": out})
}

func (s *Server) killListener(w http.ResponseWriter, r *http.Request) {
	var body struct {
		PID  int `json:"pid"`
		Port int `json:"port"`
	}
	if err := readJSON(r, &body); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	// Only processes currently listening may be killed through the API.
	var target *ports.Listener
	for _, l := range ports.List(r.Context()) {
		if l.PID == body.PID && (body.Port == 0 || l.Port == body.Port) {
			l := l
			target = &l
			break
		}
	}
	if target == nil {
		fail(w, http.StatusNotFound, fmt.Errorf("no listening process with pid %d", body.PID))
		return
	}
	if err := s.sup.KillListener(*target); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// DiscoverResult is a suggestion with a free port reserved for it.
type DiscoverResult struct {
	discover.Suggestion
	DirDisplay string `json:"dirDisplay"`
	DirConfig  string `json:"dirConfig"` // how dir would be written to the config
}

func (s *Server) discover(w http.ResponseWriter, r *http.Request) {
	cfg := s.sup.Config()
	root := cfg.Root
	if q := r.URL.Query().Get("root"); q != "" {
		root = paths.ExpandHome(q)
	}
	out := []DiscoverResult{}
	has := func(name string) bool { return s.sup.LookPath(name) != "" }
	for _, sg := range discover.Prepare(cfg, discover.Scan(root, 3, nil, has)) {
		out = append(out, DiscoverResult{Suggestion: sg, DirDisplay: paths.ShortenHome(sg.Dir), DirConfig: config.SpecDir(cfg.Root, sg.Dir)})
	}
	writeJSON(w, http.StatusOK, map[string]any{"root": paths.ShortenHome(root), "suggestions": out})
}

func (s *Server) freePort(w http.ResponseWriter, r *http.Request) {
	temporary := s.sup.TemporaryPorts()
	p := s.sup.Config().FreePort(func(p int) bool { return temporary(p) || ports.Listening(p) })
	writeJSON(w, http.StatusOK, map[string]int{"port": p})
}

// upgrade replaces the daemon's binary in place with the one at the
// optional {"exe": path}, keeping servers running; {"allowDowngrade": true}
// lets it run an older release. On success the process
// becomes the new daemon and this connection drops without a reply; a reply
// means the old daemon still runs, and says why.
func (s *Server) upgrade(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Exe            string `json:"exe"`
		AllowDowngrade bool   `json:"allowDowngrade"`
	}
	if err := readJSON(r, &body); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	if s.opt.Upgrade == nil {
		fail(w, http.StatusNotImplemented, errors.New("this daemon cannot upgrade in place"))
		return
	}
	if err := s.opt.Upgrade(body.Exe, body.AllowDowngrade); err != nil {
		fail(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// shutdown stops the daemon. The optional body {"restart": true} says a new
// daemon follows; without it the stop is deliberate and stays in effect.
func (s *Server) shutdown(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Restart bool `json:"restart"`
	}
	_ = readJSON(r, &body)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	if s.opt.Shutdown != nil {
		go func() {
			time.Sleep(100 * time.Millisecond)
			s.opt.Shutdown(body.Restart)
		}()
	}
}

// requestTimeout reads a request's timeout, such as "3m": def when it is
// empty, an error unless it is a positive duration.
func requestTimeout(text string, def time.Duration) (time.Duration, error) {
	if text == "" {
		return def, nil
	}
	d, err := time.ParseDuration(text)
	if err != nil || d <= 0 {
		return 0, errors.New("timeout must be a positive duration")
	}
	return d, nil
}
