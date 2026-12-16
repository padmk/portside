// Package server exposes the supervisor over HTTP: the JSON API used by the
// CLI and dashboard, WebSocket streams, the embedded dashboard itself, and a
// reverse proxy that serves every server at http://<name>.localhost.
package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/padmk/portside/internal/api"
	"github.com/padmk/portside/internal/app"
	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/docker"
	"github.com/padmk/portside/internal/remote"
	"github.com/padmk/portside/internal/share"
	"github.com/padmk/portside/internal/signing"
	"github.com/padmk/portside/internal/supervisor"
)

// Options configure a Server.
type Options struct {
	ConfigError string
	Supervisor  *supervisor.Supervisor
	Docker      *docker.Monitor
	ConfigPath  string
	StateDir    string
	Port        int
	// PortAuto is true when the config set no port at start, so the daemon
	// chose Port itself (the default or a fallback port).
	PortAuto bool
	UI       fs.FS // dashboard assets; nil serves a placeholder
	// Token authenticates API clients; empty disables authentication.
	Token string
	// DashboardHost is the dashboard's own host name, <label>.localhost:
	// the only host whose requests may authenticate with the session cookie.
	DashboardHost string
	// MarkStop records a deliberate stop (the stop marker's detach) before
	// the shutdown route answers a stop that no restart follows and that
	// is not a stop of everything (which wrote its own marker).
	MarkStop func() error
	// Shutdown is called, after the answer, when a client asks the daemon
	// to exit.
	Shutdown func()
	// Remote connects to the daemon on another of the owner's devices.
	Remote *remote.Manager
	// Share lets the owner's other devices connect to this daemon.
	Share *share.Manager
}

// Server is the daemon's HTTP surface.
type Server struct {
	opt           Options
	sup           *supervisor.Supervisor
	started       time.Time
	editMu        sync.Mutex // serialises config file edits
	cfgMu         sync.Mutex // guards cfgMod and shareWant
	cfgMod        time.Time
	devOrigins    map[string]bool
	shareWant     bool // the share setting last handed to Options.Share
	mux           *http.ServeMux
	codes         codes
	sessionCookie string // the dashboard cookie's value
	signatures    signing.Verifier
	epoch         string        // random per daemon start; signatures must name it
	connOwner     connOwnerFunc // nil: ports.ConnectionOwner
	// commandsClosed refuses every API request that changes something,
	// once the daemon's shutdown has drained the servers (CloseCommands).
	commandsClosed atomic.Bool
	killSys        killSystem
}

// New builds the HTTP server.
func New(opt Options) *Server {
	s := &Server{opt: opt, sup: opt.Supervisor, started: time.Now(), devOrigins: map[string]bool{},
		epoch: signing.NewEpoch(), killSys: hostKillSystem()}
	if opt.Token != "" {
		s.sessionCookie = sessionValue(opt.Token, opt.DashboardHost)
	}
	// Extra origins allowed to write, for the Vite dev server: full origins,
	// or a bare port for the dashboard host at that port.
	for o := range strings.SplitSeq(os.Getenv(app.Env("DEV_ORIGIN")), ",") {
		if o = strings.TrimSpace(o); o != "" {
			if p, err := strconv.Atoi(o); err == nil && opt.DashboardHost != "" {
				o = s.dashboardOrigin(p)
			}
			s.devOrigins[strings.TrimRight(o, "/")] = true
		}
	}
	if st, err := os.Stat(opt.ConfigPath); err == nil {
		s.cfgMod = st.ModTime()
	}
	var rev string
	if data, err := os.ReadFile(opt.ConfigPath); err == nil {
		rev = config.Revision(data)
	}
	opt.Supervisor.ApplyRead(nil, rev, opt.ConfigError, supervisor.Rename{})
	s.shareWant = opt.Supervisor.Config().Share
	opt.Share.Set(s.shareWant)
	opt.Supervisor.SetPublishedPorts(s.publishedBy)
	s.routes()
	return s
}

// Handler returns the root handler: it routes by Host between the proxy and
// the dashboard, and rejects unknown hosts to defeat DNS rebinding. The
// dashboard itself is served only on its own host; loopback addresses
// serve the API to signed clients and a page on how to open the dashboard.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := share.HostOf(r.Host)
		dashboard := s.opt.DashboardHost != "" && host == s.opt.DashboardHost
		if sub, ok := strings.CutSuffix(host, ".localhost"); ok && !dashboard && sub != app.ID && sub != "" {
			if config.IsDashboardLabel(sub) {
				s.staleDashboard(w, r)
				return
			}
			s.route(w, r, sub)
			return
		}
		if !s.allowedHost(host) {
			http.Error(w, "host not allowed", http.StatusMisdirectedRequest)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead || isWebSocket(r) {
			if !s.originAllowed(r) {
				http.Error(w, "cross-origin request refused", http.StatusForbidden)
				return
			}
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "same-origin")
		if !dashboard && s.opt.DashboardHost != "" {
			expireLegacyCookie(w, r)
			if !strings.HasPrefix(r.URL.Path, "/api/") && r.URL.Path != "/auth" {
				s.signInPage(w, http.StatusOK, app.Name+" is running")
				return
			}
		}
		if !public(r) {
			if err := s.authenticate(r); err != nil {
				fail(w, http.StatusUnauthorized, err)
				return
			}
			s.reloadIfChanged()
		} else if r.URL.Path != "/api/health" {
			s.mux.ServeHTTP(w, r)
			return
		}
		// Authenticated replies and the handshake (a client checks the proof
		// of /api/health before it signs) answer the client's challenge.
		s.proved(w, r)
	})
}

// proved serves r and proves the reply when the request carries a
// challenge: a whole reply with its status and body, a WebSocket upgrade
// (which has no body to prove) with the short proof.
func (s *Server) proved(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get(signing.HeaderChallenge) == "" || r.Method == http.MethodHead {
		s.dispatch(w, r)
		return
	}
	if isWebSocket(r) {
		signing.Prove(w.Header(), r.Header, s.opt.Token, s.epoch)
		s.dispatch(w, r)
		return
	}
	buf := &replyBuffer{ResponseWriter: w}
	s.dispatch(buf, r)
	if buf.status == 0 {
		buf.status = http.StatusOK
	}
	signing.ProveReply(w.Header(), r.Header, s.opt.Token, s.epoch, buf.status, buf.body.Bytes())
	w.WriteHeader(buf.status)
	_, _ = w.Write(buf.body.Bytes())
}

// dispatch serves r through the routes, answering a command busy once
// CloseCommands has been called, so a client retries into the next daemon.
// Reads, streams and the shutdown route, which joins the shutdown under
// way, go on to the end.
func (s *Server) dispatch(w http.ResponseWriter, r *http.Request) {
	if s.commandsClosed.Load() && r.Method != http.MethodGet && r.Method != http.MethodHead && r.URL.Path != shutdownPath {
		fail(w, http.StatusConflict, supervisor.ErrBusy)
		return
	}
	s.mux.ServeHTTP(w, r)
}

// CloseCommands refuses the API requests that change something from now
// on; the daemon calls it once its shutdown has drained the servers.
func (s *Server) CloseCommands() { s.commandsClosed.Store(true) }

// replyBuffer holds a reply back until it is complete, so its proof can
// cover the body. It does not flush: replies proved this way are not
// streams (those are WebSockets).
type replyBuffer struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
}

func (b *replyBuffer) WriteHeader(code int) {
	if b.status == 0 && code >= 200 {
		b.status = code
	}
}

func (b *replyBuffer) Write(p []byte) (int, error) {
	if b.status == 0 {
		b.status = http.StatusOK
	}
	return b.body.Write(p)
}

// allowedHost reports whether h names this daemon rather than a server:
// the dashboard host or a loopback name.
func (s *Server) allowedHost(h string) bool {
	switch h {
	case "127.0.0.1", "localhost", "::1", app.ID + ".localhost":
		return true
	}
	return s.opt.DashboardHost != "" && h == s.opt.DashboardHost
}

func (s *Server) originAllowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		// Browsers always send Origin on cross-site writes and WebSockets, so
		// its absence means a non-browser client such as the CLI.
		return true
	}
	if s.devOrigins[origin] {
		return true
	}
	// One serialized origin, as browsers send it: scheme and host only, so a
	// value with a user, path, query or fragment is no origin at all.
	u, err := url.Parse(origin)
	if err != nil || len(r.Header.Values("Origin")) != 1 || u.Scheme != "http" || u.User != nil ||
		u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" || !s.allowedHost(share.HostOf(u.Host)) {
		return false
	}
	// The page's own origin, also on another port than the daemon's, as
	// through a forwarded port (ssh -L 17878:127.0.0.1:7878).
	if strings.EqualFold(u.Host, r.Host) {
		return true
	}
	port := u.Port()
	if port == "" {
		port = "80"
	}
	return port == strconv.Itoa(s.opt.Port)
}

func isWebSocket(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}

// route picks the server for <sub>.localhost: <name>.<computer> is a server
// on the connected remote device; a plain <name> is a local server with a
// port, else a remote one of that name, so links copied on the other device
// work here.
func (s *Server) route(w http.ResponseWriter, r *http.Request, sub string) {
	name, label, onRemote := strings.Cut(sub, ".")
	if onRemote {
		if !s.proxyRemote(w, r, name, label) {
			msg := "There is no server called " + name + " on " + label + "."
			if _, err := s.opt.Remote.Route(name, label); errors.Is(err, remote.ErrNotConnected) {
				msg = app.Name + " is not connected to " + label + "."
			}
			s.proxyError(w, name, http.StatusNotFound, msg)
		}
		return
	}
	if port, local := s.sup.ActivePort(name); (!local || port <= 0) && s.proxyRemote(w, r, name, "") {
		return
	}
	s.proxy(w, r, name)
}

// proxy forwards a request for <name>.localhost to that server's port.
func (s *Server) proxy(w http.ResponseWriter, r *http.Request, name string) {
	port, ok := s.sup.ActivePort(name)
	if !ok {
		s.proxyError(w, name, http.StatusNotFound, "There is no server called "+name+".")
		return
	}
	if port <= 0 {
		s.proxyError(w, name, http.StatusNotFound, name+" has no port, so it has no web address.")
		return
	}
	address, _ := s.sup.ActiveAddress(name)
	s.forward(w, r, address, nil, name, name+" is not responding on port "+strconv.Itoa(port)+".")
}

// forward proxies r to address (host:port) through transport (nil for the
// default), answering a failure with an error page for name that says
// unreachable.
func (s *Server) forward(w http.ResponseWriter, r *http.Request, address string, transport http.RoundTripper, name, unreachable string) {
	target := &url.URL{Scheme: "http", Host: address}
	(&httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.SetXForwarded()
			pr.Out.Host = pr.In.Host // dev servers build absolute URLs from Host
		},
		Transport: transport,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			s.proxyError(w, name, http.StatusBadGateway, unreachable)
		},
	}).ServeHTTP(w, r)
}

func (s *Server) proxyError(w http.ResponseWriter, name string, code int, msg string) {
	dash := "http://127.0.0.1:" + strconv.Itoa(s.opt.Port) + "/#/" + url.PathEscape(name)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><title>%s</title>
<style>body{font:15px/1.5 system-ui,sans-serif;background:#171d23;color:#e8e4dc;display:grid;place-items:center;height:100vh;margin:0}
main{max-width:28rem;text-align:center}a{color:#e8836f}code{font-family:ui-monospace,monospace}</style>
<main><p><code>%s.localhost</code></p><h1 style="font-weight:600;font-size:20px">%s</h1>
<p><a href="%s">Open %s</a></p></main>`, app.Name, htmlEscape(name), htmlEscape(msg), dash, app.Name)
}

func htmlEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&#39;")
	return r.Replace(s)
}

// WatchConfig reloads the configuration when the file changes on disk.
func (s *Server) WatchConfig(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		s.reloadIfChanged()
	}
}

// reloadIfChanged reloads the configuration when the file's modification
// time differs from the one last loaded. Besides the periodic check it runs
// before every authenticated request, so a command right after an edit made
// outside the daemon (`add`, `rm`, an editor) sees the new file.
func (s *Server) reloadIfChanged() {
	st, err := os.Stat(s.opt.ConfigPath)
	if err != nil {
		return
	}
	s.cfgMu.Lock()
	changed := !st.ModTime().Equal(s.cfgMod)
	s.cfgMu.Unlock()
	if !changed {
		return
	}
	// Serialised with edits, so a reload never applies a file older than
	// one an edit has already applied.
	s.editMu.Lock()
	defer s.editMu.Unlock()
	s.cfgMu.Lock()
	changed = !st.ModTime().Equal(s.cfgMod)
	s.cfgMu.Unlock()
	if changed {
		_ = s.reload() // it logs the error and the dashboard shows it
	}
}

// reload re-reads the config; a broken file keeps the previous config live.
func (s *Server) reload() error {
	_, err := s.reloadRenaming(supervisor.Rename{})
	return err
}

// reloadRenaming is reload that also carries rename over (see
// Supervisor.ApplyRead); it returns why the renamed server was not
// started, "" when it was asked to or none was due.
func (s *Server) reloadRenaming(rename supervisor.Rename) (string, error) {
	// Save automatic ports first; an invalid file is reported by Parse below.
	_, portsErr := config.LoadAssignedPorts(s.opt.ConfigPath, s.sup.HeldPorts())
	st, statErr := os.Stat(s.opt.ConfigPath)
	data, err := os.ReadFile(s.opt.ConfigPath)
	var cfg *config.Config
	if err == nil {
		cfg, err = config.Parse(s.opt.ConfigPath, data)
	}
	if err == nil && portsErr != nil {
		log.Printf("config: saving automatic ports: %v", portsErr)
	}
	s.cfgMu.Lock()
	if statErr == nil {
		s.cfgMod = st.ModTime()
	}
	rev := config.Revision(data)
	if err != nil {
		s.cfgMu.Unlock()
		log.Printf("config: %v", err)
		s.sup.ApplyRead(nil, rev, err.Error(), supervisor.Rename{})
		return "", err
	}
	if err := config.CacheGood(s.opt.StateDir, s.opt.ConfigPath, data); err != nil {
		log.Printf("cache config: %v", err)
	}
	shareChanged := cfg.Share != s.shareWant
	s.shareWant = cfg.Share
	s.opt.Share.Set(cfg.Share)
	s.cfgMu.Unlock()
	if shareChanged {
		go s.opt.Share.Apply(context.Background())
	}
	if cfg.Port != s.opt.Port {
		// A port the daemon chose itself stays while the config sets none.
		if !cfg.PortAuto || !s.opt.PortAuto {
			cfg.Warnings = append(cfg.Warnings, fmt.Sprintf("port changed to %d; restart the daemon to apply", cfg.Port))
		}
		cfg.Port = s.opt.Port
	}
	return s.sup.ApplyRead(cfg, rev, "", rename), nil
}

// warnings returns the config's warnings and, when the previous daemon's
// state could not be read or the server state could not be saved, a
// warning about that.
func (s *Server) warnings(cfg []string) []string {
	out := cfg
	if why := s.sup.UnreadableState(); why != "" {
		out = append(slices.Clone(out), "servers were not restored, the previous state could not be read: "+why)
	}
	if err := s.sup.SaveError(); err != "" {
		out = append(slices.Clone(out), supervisor.StopNotSaved+err)
	}
	return out
}

// ── JSON helpers ─────────────────────────────────────────────────────────

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// fail answers err with the status errorKind gives it, or code.
func fail(w http.ResponseWriter, code int, err error) {
	e := api.Error{Error: err.Error()}
	status, c, retryable := errorKind(err)
	if status != 0 {
		code = status
	}
	e.Code, e.Retryable = c, retryable
	writeJSON(w, code, e)
}

// errorKind is the HTTP status, wire code and retryable flag of a request's
// error, the one place every route and bulk result reads them: a busy
// server or daemon is 409 "busy" and retryable, a held port 409
// "port_busy", a stop whose intent was not saved 500 "not_saved", a server
// the daemon does not have 404, and a request a later one undid 409.
// Status 0 leaves the route's own.
func errorKind(err error) (status int, code string, retryable bool) {
	switch {
	case errors.Is(err, supervisor.ErrBusy):
		return http.StatusConflict, "busy", true
	case errors.Is(err, supervisor.ErrPortBusy):
		return http.StatusConflict, "port_busy", false
	case errors.Is(err, supervisor.ErrNotSaved):
		return http.StatusInternalServerError, "not_saved", false
	case errors.Is(err, supervisor.ErrNotFound):
		return http.StatusNotFound, "", false
	case errors.Is(err, supervisor.ErrOverridden):
		return http.StatusConflict, "", false
	}
	return 0, "", false
}

func readJSON(r *http.Request, v any) error {
	if r.ContentLength == 0 {
		return nil
	}
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20))
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	return nil
}

// ── static UI ────────────────────────────────────────────────────────────

func (s *Server) serveUI(w http.ResponseWriter, r *http.Request) {
	if s.opt.UI == nil {
		s.placeholder(w)
		return
	}
	p := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
	if p == "" {
		p = "index.html"
	}
	f, err := fs.Stat(s.opt.UI, p)
	if err != nil || f.IsDir() {
		p = "index.html" // client-side routes
		if _, err := fs.Stat(s.opt.UI, p); err != nil {
			s.placeholder(w)
			return
		}
	}
	if strings.HasPrefix(p, "assets/") {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	http.ServeFileFS(w, r, s.opt.UI, p)
}

func (s *Server) placeholder(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><title>%s</title>
<body style="font:15px system-ui;background:#171d23;color:#e8e4dc;padding:3rem">
<h1 style="font-size:20px">%s is running</h1><p>The dashboard was not built into this binary. Run <code>make build</code>.</p>
<p>API: <a style="color:#e8836f" href="/api/state">/api/state</a></p>`, app.Name, app.Name)
}
