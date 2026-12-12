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

	"github.com/padmk/portside/internal/api"
	"github.com/padmk/portside/internal/app"
	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/discover"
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
	m.HandleFunc("POST "+shutdownPath, s.shutdown)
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

func (s *Server) healthInfo() api.Daemon {
	return api.Daemon{App: app.ID, Name: app.Name, Version: app.Version, API: api.APIVersion, PID: os.Getpid(), Port: s.opt.Port, StartedAt: s.started,
		SampleIntervalMs:     int(supervisor.SampleInterval / time.Millisecond),
		IdleSampleIntervalMs: int(supervisor.IdleSampleInterval / time.Millisecond)}
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.healthInfo())
}

// snapshot is the state as r's client may see it.
func (s *Server) snapshot(r *http.Request) api.State {
	cfg := s.sup.Config()
	rev, configErr := s.sup.ConfigRead() // one published pair, never torn
	views := s.sup.Snapshot(s.opt.Port)
	var paired []share.DeviceStatus
	if !fromPeer(r) {
		paired = s.opt.Share.Status().Devices
	}
	return api.State{
		Daemon: s.healthInfo(),
		Config: api.ConfigInfo{
			Path:        s.opt.ConfigPath,
			PathDisplay: paths.ShortenHome(s.opt.ConfigPath),
			Root:        paths.ShortenHome(cfg.Root),
			Error:       configErr,
			Warnings:    s.warnings(cfg.Warnings),
			StateDir:    paths.ShortenHome(s.opt.StateDir),
			Revision:    rev,
			Notify:      cfg.Notify,
		},
		Servers:      views,
		Groups:       cfg.Groups(),
		GroupActions: api.GroupActionsOf(views),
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

// targetKnown says a request of kind can name name: a start or restart a
// configured server or copy, a stop any record the loop still holds, so a
// removed server with a live run stops by name.
func (s *Server) targetKnown(kind, name string) bool {
	if kind == "stop" {
		return s.sup.Known(name)
	}
	_, ok := s.sup.Lookup(name)
	return ok
}

func (s *Server) action(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		var body api.ActionRequest
		if err := readJSON(r, &body); err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		if !s.targetKnown(kind, name) {
			fail(w, http.StatusNotFound, fmt.Errorf("unknown server %q", name))
			return
		}
		wait, err := requestTimeout(body.Timeout, 0)
		if err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		switch kind {
		case "start":
			s.replyStart(w, s.sup.StartTogether([]string{name}, supervisor.StartOptions{})[0])
			return
		case "restart":
			// With a timeout the restart answers for its fresh run once it
			// is ready, within that one timeout.
			s.replyStart(w, s.sup.RestartTogether([]string{name}, readyOptions(r, wait))[0]) //nolint:contextcheck // the stop, start and hooks outlive the request
			return
		}
		if err := s.sup.Dismiss(name); err != nil { //nolint:contextcheck // a stop and the hooks it runs outlive the request
			fail(w, http.StatusBadRequest, err)
			return
		}
		if v := s.view(name); v != nil {
			writeJSON(w, http.StatusOK, v)
			return
		}
		// A stopped temporary server is gone; report it as stopped.
		writeJSON(w, http.StatusOK, api.View{Name: name, Status: api.Stopped})
	}
}

func (s *Server) view(name string) *api.View {
	for _, v := range s.sup.Snapshot(s.opt.Port) {
		if v.Name == name {
			return &v
		}
	}
	return nil
}

// readyOptions are the options of a start or restart of request r that
// waits for readiness within timeout; zero waits for no readiness.
func readyOptions(r *http.Request, timeout time.Duration) supervisor.StartOptions {
	if timeout <= 0 {
		return supervisor.StartOptions{}
	}
	return supervisor.StartOptions{UntilReady: true, Timeout: timeout, Done: r.Context().Done()}
}

// replyStart answers a start or restart with its result: the view of the
// record it answered for, from the step that answered it. A run that did
// not become ready is a conflict that carries that view, any other
// refusal a bad request, and a record replaced since the answer
// ErrReplacedSince.
func (s *Server) replyStart(w http.ResponseWriter, res supervisor.Result) {
	v, current := s.sup.ReplyView(res, s.opt.Port)
	switch {
	case errors.As(res.Err, new(*supervisor.NotReadyError)):
		writeJSON(w, http.StatusConflict, api.StartRefusal{Error: res.Err.Error(), Server: v})
	case res.Err != nil:
		fail(w, http.StatusBadRequest, res.Err)
	case !current:
		fail(w, http.StatusConflict, supervisor.ErrReplacedSince)
	default:
		writeJSON(w, http.StatusOK, v)
	}
}

// ensure starts a server if needed and waits until it is ready. Agents use
// it to get a working URL without ever launching a duplicate.
func (s *Server) ensure(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var body api.EnsureRequest
	if err := readJSON(r, &body); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	timeout, err := requestTimeout(body.Timeout, supervisor.ReadyTimeout)
	if err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	deadline := time.Now().Add(timeout)
	if body.Dir != "" {
		target, err := s.sup.ForCheckout(name, body.Dir, deadline) //nolint:contextcheck // bounded by deadline; a copy it adds outlives the request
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
	// A task runs again, or the run in progress answers; a ready server
	// answers at once.
	if timeout > 0 {
		// The copy's preparation and the wait for readiness share one deadline.
		timeout = max(time.Until(deadline), time.Millisecond)
	}
	s.replyStart(w, s.sup.StartTogether([]string{name}, readyOptions(r, timeout))[0]) //nolint:contextcheck // a start and the hooks it runs outlive the request
}

func (s *Server) bulk(w http.ResponseWriter, r *http.Request) {
	var body api.BulkRequest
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
		if names, err = s.bulkNames(cfg, body); err != nil {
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
	opt := supervisor.StartOptions{}
	if body.Wait {
		timeout, err := requestTimeout(body.Timeout, supervisor.ReadyTimeout)
		if err != nil {
			fail(w, http.StatusBadRequest, err)
			return
		}
		opt = readyOptions(r, timeout)
	}
	res := make([]api.BulkResult, len(names))
	for i, n := range names {
		res[i].Name = n
	}
	parallel := func(fn func(string) error) {
		var wg sync.WaitGroup
		for i, n := range names {
			wg.Add(1)
			go func(i int, n string) {
				defer wg.Done()
				if err := fn(n); err != nil && res[i].Error == "" {
					failResult(&res[i], err)
				}
			}(i, n)
		}
		wg.Wait()
	}
	together := func(results []supervisor.Result) {
		for i, r := range results {
			switch v, current := s.sup.ReplyView(r, s.opt.Port); {
			case r.Err != nil:
				failResult(&res[i], r.Err)
			case !body.Wait:
			case !current:
				failResult(&res[i], supervisor.ErrReplacedSince)
			default:
				res[i].Server = v
			}
		}
	}
	switch body.Action {
	case "start":
		together(s.sup.StartTogether(names, opt)) //nolint:contextcheck // the starts and the hooks they run outlive the request
	case "stop":
		// Each target as the batch decided it before any Stop of the
		// batch was sent.
		batch := s.sup.DecideStops(names)
		parallel(func(n string) error { return s.sup.DismissDecided(n, batch) })
	case "restart":
		together(s.sup.RestartTogether(names, opt)) //nolint:contextcheck // the stops, starts and the hooks they run outlive the request, as with Stop and Start
	default:
		fail(w, http.StatusBadRequest, fmt.Errorf("unknown action %q", body.Action))
		return
	}
	writeJSON(w, http.StatusOK, api.BulkReply{Results: res})
}

// failResult sets the result's error: the result names its server, so a start
// that did not become ready gives only its reason.
func failResult(r *api.BulkResult, err error) {
	r.Error = err.Error()
	if notReady, ok := errors.AsType[*supervisor.NotReadyError](err); ok {
		r.Error = notReady.Reason
	}
	_, r.Code, r.Retryable = errorKind(err)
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

// configuredServer says the config has a server named n.
func configuredServer(cfg *config.Config, n string) bool {
	_, ok := cfg.Server(n)
	return ok
}

// configuredGroup says a configured server belongs to the group n.
func configuredGroup(cfg *config.Config, n string) bool {
	return slices.ContainsFunc(cfg.Servers, func(sv config.Server) bool { return sv.Group == n })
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
	w.Header().Set("Content-Security-Policy", remote.UntrustedCSP)
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Cache-Control", "max-age=300")
	_, _ = w.Write(data)
}

// ── ports and discovery ──────────────────────────────────────────────────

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
	published := map[int]*api.ContainerRef{}
	for _, c := range s.dockerState(nil).Containers {
		for _, p := range c.Ports {
			if p.Proto == "tcp" {
				published[p.Public] = &api.ContainerRef{Name: c.Name, Service: c.Service, Server: c.Server}
			}
		}
	}
	var out []api.ListenerView
	list := ports.Sockets(r.Context())
	// The tokens name each process to the kill action (portkill.go).
	s.killSys.procs.Identify(r.Context(), list)
	for _, l := range list {
		v := api.ListenerView{Listener: l, CwdDisplay: paths.ShortenHome(l.Cwd), Server: byPort[l.Port]}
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
	writeJSON(w, http.StatusOK, api.Listeners{Listeners: out})
}

func (s *Server) discover(w http.ResponseWriter, r *http.Request) {
	cfg := s.sup.Config()
	root := cfg.Root
	if q := r.URL.Query().Get("root"); q != "" {
		root = paths.ExpandHome(q)
	}
	out := []api.DiscoverResult{}
	has := func(name string) bool { return s.sup.LookPath(name) != "" }
	for _, sg := range discover.Prepare(cfg, discover.Scan(root, 3, nil, has)) {
		out = append(out, api.DiscoverResult{Suggestion: sg, DirDisplay: paths.ShortenHome(sg.Dir), DirConfig: config.SpecDir(cfg.Root, sg.Dir)})
	}
	writeJSON(w, http.StatusOK, api.Suggestions{Root: paths.ShortenHome(root), Suggestions: out})
}

func (s *Server) freePort(w http.ResponseWriter, r *http.Request) {
	held := s.sup.HeldPorts()
	p := s.sup.Config().FreePort(func(p int) bool { return held(p) || ports.Listening(p) })
	writeJSON(w, http.StatusOK, api.FreePort{Port: p})
}

// shutdownPath is the shutdown route, which dispatch lets through after
// CloseCommands: a second stop joins the one under way.
const shutdownPath = "/api/shutdown"

// shutdown ends the daemon, which leaves its servers running (detach).
// The optional body {"restart": true} says a new daemon follows; without
// it the stop is deliberate and stays in effect: its marker is written
// before the answer, so a crash right after the answer cannot bring the
// daemon and its restores back. {"all": true} comes from a stop of
// everything, which wrote its own marker and stops the servers once this
// daemon released daemon.lock.
func (s *Server) shutdown(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Restart bool `json:"restart"`
		All     bool `json:"all"`
	}
	if err := readJSON(r, &body); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	if !body.Restart && !body.All && s.opt.MarkStop != nil {
		if err := s.opt.MarkStop(); err != nil {
			fail(w, http.StatusInternalServerError, fmt.Errorf("the stop could not be recorded, so the daemon keeps running: %w", err))
			return
		}
	}
	// Accepted from here on: no server starts, whichever route asked for
	// it.
	s.sup.BeginShutdown() //nolint:contextcheck // what the refusal settles lives as long as the daemon, not this request
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	if s.opt.Shutdown != nil {
		go func() {
			time.Sleep(100 * time.Millisecond)
			s.opt.Shutdown()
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

// bulkNames resolves the targets of a bulk request. A stop also takes a
// name the config no longer has as a server while the loop still holds it,
// in names (where it may also be a group, whose members stay targets) and in
// servers.
func (s *Server) bulkNames(cfg *config.Config, body api.BulkRequest) ([]string, error) {
	var names, servers, removed []string
	stop := body.Action == "stop"
	for _, n := range body.Names {
		gone := stop && s.sup.Known(n) && !configuredServer(cfg, n)
		if gone {
			removed = append(removed, n)
		}
		if !gone || configuredGroup(cfg, n) {
			names = append(names, n)
		}
	}
	for _, n := range body.Servers {
		if stop && s.sup.Known(n) && !configuredServer(cfg, n) {
			removed = append(removed, n)
			continue
		}
		servers = append(servers, n)
	}
	if len(names) == 0 && len(servers) == 0 {
		return removed, nil
	}
	resolved, err := s.resolve(cfg, config.Targets{Names: names, Servers: servers})
	if err != nil {
		return nil, err
	}
	for _, n := range removed {
		if !slices.Contains(resolved, n) {
			resolved = append(resolved, n)
		}
	}
	return resolved, nil
}
