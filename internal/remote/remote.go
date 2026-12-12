// Package remote connects this daemon to the daemon on another of the
// owner's devices (see package share for the other side). While connected it
// relays the dashboard's API calls and WebSockets, serves the remote servers
// at http://<name>.<computer>.localhost through this daemon's proxy, and
// forwards each running remote server's port to the same port here, so links
// such as http://127.0.0.1:5173 open as if the servers ran on this machine,
// except ports the user turned off for that computer (mirrors.go).
//
// All traffic travels over the tailnet as HTTP to Tailscale Serve on the
// other device; raw TCP for ports is carried in WebSockets to /api/tunnel.
package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/padmk/portside/internal/app"
	"github.com/padmk/portside/internal/notify"
	"github.com/padmk/portside/internal/share"
	"github.com/padmk/portside/internal/tailnet"
)

// Connection states.
const (
	Connecting   = "connecting"
	Open         = "open"
	Reconnecting = "reconnecting"
)

// Mirror is a remote port forwarded to this machine: to the same port, or
// to Local when the user chose another one.
type Mirror struct {
	Port      int    `json:"port"`
	Local     int    `json:"local,omitempty"`
	Server    string `json:"server,omitempty"`
	Container string `json:"container,omitempty"`
	// State is "mirrored", "busy" when the port is taken here, "off" when
	// the user turned its forwarding off, or "limit" when more ports are
	// forwarded than this computer allows (forwardLimit).
	State string `json:"state"`
}

// Info describes the connection for the dashboard.
type Info struct {
	Peer    tailnet.Node `json:"peer"`
	Status  string       `json:"status"`
	Error   string       `json:"error,omitempty"`
	Version string       `json:"version,omitempty"`
	// LocalPort is this daemon's port, used in *.localhost URLs.
	LocalPort int       `json:"localPort"`
	Mirrors   []Mirror  `json:"mirrors"`
	Since     time.Time `json:"since"`
}

// ErrNotConnected is returned when no remote is connected, or another one is.
var ErrNotConnected = errors.New("not connected")

// ErrUnknownServer is returned for a server the remote does not have.
var ErrUnknownServer = errors.New("unknown server")

// ErrForwardingOff is returned for a server whose port the user turned off.
var ErrForwardingOff = errors.New("forwarding is off")

// Manager holds at most one connection.
type Manager struct {
	localPort int
	// maxForwarded is how many ports of the connected computer may be
	// forwarded here (forwardLimit).
	maxForwarded int
	mirrorWork   int // see the constant
	ts           *tailnet.Cache
	tokens       *tokens
	store        *store

	// reach finds a device's daemon for Connect (reachDaemon unless a test
	// sets another).
	reach func(context.Context, tailnet.Node, share.Credential) (reached, error)

	mu sync.Mutex
	c  *conn
	// forwarded is replaced under mu and read without it by the supervisor.
	forwarded atomic.Pointer[forwardedPorts]
	// op is the generation of the latest Connect, Resume, Disconnect or
	// Close; a Connect or Resume installs its connection only while it
	// still holds the latest (beginLocked).
	op       uint64
	known    map[string]int // daemon port per peer, learned by discovery
	wanted   func(port int) bool
	subs     notify.Signals
	infoSubs notify.Signals
}

// New creates a manager for the daemon listening on localPort that keeps
// its pairings in stateDir.
func New(localPort int, stateDir string, ts *tailnet.Cache) *Manager {
	m := &Manager{localPort: localPort, maxForwarded: forwardLimit(), mirrorWork: mirrorWork, ts: ts, tokens: newTokens(stateDir), store: newStore(stateDir), known: map[string]int{}}
	m.reach = m.reachDaemon
	return m
}

// Subscribe returns a channel signalled on every change, including each new
// remote state. SubscribeInfo is signalled only when Info changes.
func (m *Manager) Subscribe() chan struct{}     { return m.subs.Subscribe() }
func (m *Manager) SubscribeInfo() chan struct{} { return m.infoSubs.Subscribe() }

// Unsubscribe removes a channel from either set.
func (m *Manager) Unsubscribe(ch chan struct{}) {
	m.subs.Unsubscribe(ch)
	m.infoSubs.Unsubscribe(ch)
}

func (m *Manager) notify(info bool) {
	m.subs.Notify()
	if info {
		m.infoSubs.Notify()
	}
}

// Info describes the current connection, or nil.
func (m *Manager) Info() *Info {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.c == nil {
		return nil
	}
	info := m.c.infoLocked()
	return &info
}

// Disconnect ends the current connection, and the daemon no longer
// resumes it when it starts.
func (m *Manager) Disconnect() {
	// Forgotten under the lock that ends the connection, so a Connect
	// finishing meanwhile cannot save it again (see Connect).
	m.mu.Lock()
	m.beginLocked()
	err := m.store.setConnection(nil)
	c := m.c
	m.setConnLocked(nil)
	m.mu.Unlock()
	if err != nil {
		log.Printf("remote: %v", err)
	}
	if c != nil {
		m.ended(c)
	}
}

// Close ends the current connection as the daemon stops; the next daemon
// resumes it.
func (m *Manager) Close() {
	m.mu.Lock()
	m.beginLocked()
	m.mu.Unlock()
	if c := m.current(); c != nil {
		m.disconnect(c)
	}
}

// disconnect ends c if it is still the current connection.
func (m *Manager) disconnect(c *conn) {
	m.mu.Lock()
	if m.c != c {
		m.mu.Unlock()
		return
	}
	m.setConnLocked(nil)
	m.mu.Unlock()
	m.ended(c)
}

// ended closes c, which is no longer the current connection.
func (m *Manager) ended(c *conn) {
	c.close()
	log.Printf("remote: disconnected from %s", c.node.DNSName)
	m.notify(true)
}

func (m *Manager) setConnLocked(c *conn) {
	old := m.c
	m.c = c
	m.forwarded.Store(nil)
	if old != nil {
		old.settled.Broadcast()
	}
}

func (m *Manager) current() *conn {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.c
}

type conn struct {
	m      *Manager
	node   tailnet.Node
	ctx    context.Context
	cancel context.CancelFunc
	peerTr *http.Transport // API calls and tunnels
	devTr  *http.Transport // remote dev servers, dialled through tunnels
	since  time.Time
	cred   share.Credential // what the remote issued to this device at pairing
	found  time.Time        // when stream last looked for the daemon's port

	// Guarded by m.mu.
	host    string // DNS name and port of the remote daemon
	port    int
	epoch   string // the remote listener's epoch, from its last proof
	status  string
	down    time.Time // when the connection was lost; zero while open
	err     string
	version string
	state   json.RawMessage
	servers map[string]int               // remote server name to port
	want    map[int]Mirror               // by remote port
	order   []int                        // wanted remote ports, servers first
	next    int                          // index in order where reconcileLocked resumes
	jobs    []*mirrorJob                 // planned by reconcileLocked, run by update
	binding map[int]int                  // local ports with a bind job running
	settled *sync.Cond                   // on m.mu: signalled when jobs finish
	mirrors map[int]*mirror              // by remote port
	locals  map[int]int                  // remote port to the local port chosen for it
	off     map[int]bool                 // remote ports the user turned off
	held    map[int]time.Time            // local ports left free for a local server
	tunnels map[int]map[*tunnel]struct{} // open connections by remote port
}

func newConn(m *Manager, node tailnet.Node, port int, cred share.Credential, tr *http.Transport) *conn {
	ctx, cancel := context.WithCancel(context.Background())
	c := &conn{m: m, node: node, host: net.JoinHostPort(node.DNSName, strconv.Itoa(port)),
		ctx: ctx, cancel: cancel, peerTr: tr, since: time.Now(), status: Open, port: port, cred: cred,
		servers: map[string]int{}, mirrors: map[int]*mirror{}, held: map[int]time.Time{},
		locals: m.store.locals(node.DNSName), off: m.store.off(node.DNSName), tunnels: map[int]map[*tunnel]struct{}{},
		binding: map[int]int{}, settled: sync.NewCond(&m.mu)}
	c.devTr = &http.Transport{
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			_, p, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			port, err := strconv.Atoi(p)
			if err != nil {
				return nil, err
			}
			return c.dialPort(ctx, port)
		},
		MaxIdleConnsPerHost: 32,
		IdleConnTimeout:     60 * time.Second,
	}
	return c
}

func (c *conn) close() {
	c.cancel()
	c.m.mu.Lock()
	for _, mr := range c.mirrors {
		mr.close()
	}
	c.mirrors = map[int]*mirror{}
	c.m.mu.Unlock()
	c.peerTr.CloseIdleConnections()
	c.devTr.CloseIdleConnections()
}

func (c *conn) infoLocked() Info {
	info := Info{Peer: c.node, Status: c.status, Error: c.err, Version: c.version,
		LocalPort: c.m.localPort, Mirrors: []Mirror{}, Since: c.since}
	for _, mr := range c.mirrors {
		state := "busy"
		switch {
		case c.off[mr.port]:
			state = "off"
		case mr.over:
			state = "limit"
		case len(mr.lns) > 0:
			state = "mirrored"
		}
		local := 0
		if mr.local != mr.port {
			local = mr.local
		}
		info.Mirrors = append(info.Mirrors, Mirror{Port: mr.port, Local: local, Server: mr.server, Container: mr.container, State: state})
	}
	sort.Slice(info.Mirrors, func(i, j int) bool { return info.Mirrors[i].Port < info.Mirrors[j].Port })
	return info
}

// update changes the connection under the lock, runs the mirror jobs fn
// planned without it, and notifies subscribers, telling info subscribers
// only when Info changed.
func (c *conn) update(fn func()) {
	c.m.mu.Lock()
	if c.m.c != c {
		c.m.mu.Unlock()
		return
	}
	before, state := c.infoLocked(), c.state
	fn()
	if jobs := c.jobs; len(jobs) > 0 {
		c.jobs = nil
		c.publishForwardedLocked()
		c.m.mu.Unlock()
		for _, j := range jobs {
			j.run(c)
		}
		c.m.mu.Lock()
		c.finishLocked(jobs)
	}
	c.publishForwardedLocked()
	after := c.infoLocked()
	// Peer, LocalPort and Since are constant for this connection.
	changed := before.Status != after.Status || before.Error != after.Error ||
		before.Version != after.Version || !slices.Equal(before.Mirrors, after.Mirrors)
	latest := c.state
	c.m.mu.Unlock()
	if changed || !bytes.Equal(state, latest) {
		c.m.notify(changed)
	}
}

func (c *conn) setStatus(status string, err error) {
	c.update(func() {
		c.status = status
		switch {
		case status == Open:
			c.down = time.Time{}
		case c.down.IsZero():
			c.down = time.Now()
		}
		c.err = ""
		if err != nil {
			c.err = friendly(c.node.Name, err)
		}
	})
}

func friendly(name string, err error) string {
	if e, ok := errors.AsType[*Error](err); ok {
		return e.Msg
	}
	if errors.Is(err, errUnverified) {
		return name + " could not prove it is the computer this one paired with"
	}
	msg := err.Error()
	// The WebSocket library reports a refused handshake as "... but got <status>".
	switch {
	case strings.Contains(msg, "got 403"):
		return name + " refused the connection"
	case strings.Contains(msg, "got 502"), strings.Contains(msg, "got 404"):
		return app.Name + " on " + name + " is not running or not shared"
	}
	return name + " is not reachable"
}

// run follows the remote's event stream until the connection is closed.
func (c *conn) run() {
	go c.retryMirrors()
	delay := time.Second
	for {
		started := time.Now()
		err := c.stream()
		if c.ctx.Err() != nil {
			return
		}
		if time.Since(started) > time.Minute {
			delay = time.Second
		}
		log.Printf("remote: %s: %v", c.node.DNSName, err)
		if errors.Is(err, errRevoked) {
			// Revoked on the other side: end the connection and stop resuming
			// it. The credential stays until pairing again replaces it, since
			// the reply that said so cannot prove where it came from.
			if err := c.m.store.forget(c.node.DNSName); err != nil {
				log.Printf("remote: %v", err)
			}
			c.m.disconnect(c)
			return
		}
		c.setStatus(Reconnecting, err)
		select {
		case <-c.ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(delay*2, 15*time.Second)
	}
}

// errRevoked means the remote no longer accepts this device's pairing.
var errRevoked = errors.New("the pairing was removed on the other computer")

// errUnverified means the other side could not prove it holds the key.
var errUnverified = errors.New("the other computer could not prove it is the one this computer paired with")

// errPeerRefused means the other side refused a relayed request without a
// proof, as its guard does: unauthorized (the pairing may be gone) or, for
// errPeerRejected, forbidden (sharing restarted or the clocks differ).
var (
	errPeerRefused  = errors.New("the other computer refused the request")
	errPeerRejected = errors.New("the other computer rejected the request")
)

// dialWS opens a signed WebSocket to the remote daemon and checks that the
// daemon proved it holds the pairing key in its reply.
func (c *conn) dialWS(ctx context.Context, uri string) (*websocket.Conn, error) {
	// Bound the upgrade for both the event stream and port tunnels. Once
	// connected they each run until closed, even after this deadline.
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	h := peerHeader(&c.cred, c.currentEpoch(), http.MethodGet, uri, nil)
	challenge := share.Challenge(h)
	host, _ := c.address()
	ws, res, err := websocket.Dial(ctx, "wss://"+host+uri, &websocket.DialOptions{ //nolint:bodyclose // Dial closes the response body itself
		HTTPClient: &http.Client{Transport: c.peerTr, CheckRedirect: noRedirects, Timeout: 0 /* a WebSocket lives as long as its connection */}, HTTPHeader: h})
	if err != nil {
		if res != nil && res.StatusCode == http.StatusUnauthorized {
			return nil, errRevoked
		}
		return nil, err
	}
	if _, ok := c.cred.Proven(challenge, res.Header); !ok {
		ws.CloseNow()
		return nil, errUnverified
	}
	return ws, nil
}

// address returns the remote daemon's host (DNS name and port) and port.
func (c *conn) address() (string, int) {
	c.m.mu.Lock()
	defer c.m.mu.Unlock()
	return c.host, c.port
}

// moveTo follows the remote daemon to port, where it answered after taking
// another automatic port, and keeps that port for resuming unless the
// connection was ended or replaced meanwhile.
func (c *conn) moveTo(port int) {
	if c.ctx.Err() != nil {
		return
	}
	c.m.mu.Lock()
	c.host, c.port = net.JoinHostPort(c.node.DNSName, strconv.Itoa(port)), port
	c.m.mu.Unlock()
	log.Printf("remote: %s now answers on port %d", c.node.DNSName, port)
	if err := c.m.store.movePort(c.node.DNSName, port); err != nil {
		log.Printf("remote: %v", err)
	}
}

func (c *conn) currentEpoch() string {
	c.m.mu.Lock()
	defer c.m.mu.Unlock()
	return c.epoch
}

func (c *conn) stream() error {
	// Each (re)connection first checks that the daemon answering is the one
	// this device paired with, before trusting the state it sends.
	_, port := c.address()
	_, epoch, err := call(c.ctx, c.peerTr, c.node, port, &c.cred, "", http.MethodGet, "/api/hello", nil, nil)
	if err != nil {
		var e *Error
		if errors.As(err, &e) && e.Status == http.StatusUnauthorized {
			return errRevoked
		}
		// The daemon may have restarted on another automatic port; follow
		// it only where it proves it holds the pairing key. Looking probes
		// every candidate port, so a computer that stays away is asked at
		// most once a minute.
		if time.Since(c.found) < time.Minute {
			return err
		}
		c.found = time.Now()
		found, _, foundEpoch, ferr := c.m.findPort(c.ctx, c.peerTr, c.node, &c.cred)
		if ferr != nil {
			return err
		}
		if found != port {
			c.moveTo(found)
		}
		epoch = foundEpoch
	}
	c.m.mu.Lock()
	c.epoch = epoch
	c.m.mu.Unlock()
	ws, err := c.dialWS(c.ctx, "/api/events")
	if err != nil {
		return err
	}
	defer ws.CloseNow()
	ws.SetReadLimit(64 << 20)
	c.setStatus(Open, nil)
	// A silent network partition would otherwise go unnoticed until TCP
	// keepalive gives up, minutes later.
	ctx, cancel := context.WithCancel(c.ctx)
	defer cancel()
	go func() {
		t := time.NewTicker(15 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				pctx, pcancel := context.WithTimeout(ctx, 10*time.Second)
				err := ws.Ping(pctx)
				pcancel()
				if err != nil && ctx.Err() == nil {
					ws.CloseNow()
					return
				}
			}
		}
	}()
	for {
		_, data, err := ws.Read(ctx)
		if err != nil {
			return err
		}
		// Only an object is a state; JSON null would decode into an empty one.
		var rs remoteState
		if bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) && json.Unmarshal(data, &rs) == nil {
			c.apply(data, &rs)
		}
	}
}

// apply stores a remote state and updates the port mirrors to match it.
func (c *conn) apply(data []byte, rs *remoteState) {
	servers := map[string]int{}
	want := map[int]Mirror{}
	// A remote port that may not be bound here is still listed, as busy, so
	// it can be forwarded to another local port; reconcileLocked checks the
	// local one and the limit.
	var order []int
	add := func(mr Mirror) {
		if _, taken := want[mr.Port]; !taken {
			want[mr.Port] = mr
			order = append(order, mr.Port)
		}
	}
	for _, s := range rs.Servers {
		port := s.Port
		if u, err := url.Parse(s.URL); err == nil && u.Port() != "" {
			port, _ = strconv.Atoi(u.Port())
		}
		if port <= 0 {
			continue
		}
		servers[s.Name] = port
		if s.PID != 0 {
			add(Mirror{Port: port, Server: s.Name})
		}
	}
	for _, ct := range rs.Docker.Containers {
		if ct.State != "running" {
			continue
		}
		for _, p := range ct.Ports {
			if p.Proto == "tcp" && p.Public > 0 {
				add(Mirror{Port: p.Public, Container: ct.Name})
			}
		}
	}
	c.update(func() {
		c.state = data
		c.version = rs.Daemon.Version
		c.servers = servers
		c.want = want
		c.order = order
		c.reconcileLocked()
	})
}

// ── relaying ────────────────────────────────────────────────────────────

// Route is how to reach a remote server: dial 127.0.0.1:Port through Transport.
type Route struct {
	Peer      string
	Port      int
	Transport http.RoundTripper
	// Done ends with the connection; requests through the route, upgraded
	// WebSockets included, must end with it.
	Done context.Context
}

// Bind returns r with a context that also ends when life does, and a
// function that releases the link. A reverse proxy closes an upgraded
// connection when its request context ends.
func Bind(r *http.Request, life context.Context) (*http.Request, func()) {
	ctx, cancel := context.WithCancel(r.Context())
	stop := context.AfterFunc(life, cancel)
	return r.WithContext(ctx), func() { stop(); cancel() }
}

// Route finds the remote server called name. label, when set, must be the
// connected device's DNS label. A server whose port is turned off gets
// ErrForwardingOff, with Peer and Port set for the answer.
func (m *Manager) Route(name, label string) (Route, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.c
	if c == nil || (label != "" && !strings.EqualFold(label, c.node.Label)) {
		return Route{}, ErrNotConnected
	}
	port, ok := c.servers[name]
	if !ok {
		return Route{}, ErrUnknownServer
	}
	if c.off[port] {
		return Route{Peer: c.node.Name, Port: port}, ErrForwardingOff
	}
	return Route{Peer: c.node.Name, Port: port, Transport: c.devTr, Done: c.ctx}, nil
}

// PathPrefix is where the dashboard reaches the remote daemon's API, as
// PathPrefix/<DNS name of the device it expects>/...
const PathPrefix = "/api/peer"

// maxRelayBody bounds a relayed request body; the remote accepts no more.
const maxRelayBody = 8 << 20

// maxRelayReply bounds a relayed reply body. This daemon may hold a whole
// reply to prove it to its own client, so a computer that was taken over
// cannot make it hold more; API replies are far smaller (container logs,
// the largest, stop at 16 MiB).
const maxRelayReply = 64 << 20

var errReplyTooLarge = fmt.Errorf("the other computer's reply is larger than %d MiB", maxRelayReply>>20)

// relayIdle is how long a relayed reply body may go without data before it
// is aborted. A reply may take long to start, as a container recreate
// replies once it is done, but its body then arrives at once.
var relayIdle = time.Minute

// cappedBody fails a reply body once it has given more than maxRelayReply
// bytes, and closes it once no data came for relayIdle, which aborts the
// relayed reply.
type cappedBody struct {
	io.ReadCloser
	read int64
	idle *time.Timer
}

func newCappedBody(body io.ReadCloser) *cappedBody {
	b := &cappedBody{ReadCloser: body}
	b.idle = time.AfterFunc(relayIdle, func() { _ = body.Close() })
	return b
}

func (b *cappedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.idle.Reset(relayIdle)
	b.read += int64(n)
	if b.read > maxRelayReply {
		return n, errReplyTooLarge
	}
	return n, err
}

func (b *cappedBody) Close() error {
	b.idle.Stop()
	return b.ReadCloser.Close()
}

// noRedirects keeps a client on the address it was given: a redirect from
// the other computer is returned as its reply, never followed with the
// request's signature and body.
func noRedirects(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func writeError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// ServeAPI relays a request for PathPrefix/<DNS name>/... to the remote
// daemon's /api/..., refusing it when the named device is not the connected
// one, so a request made while a window showed another computer never runs
// on this one. The caller has already authenticated the request.
func (m *Manager) ServeAPI(w http.ResponseWriter, r *http.Request) {
	c := m.current()
	if c == nil {
		writeError(w, http.StatusConflict, "not connected to another computer")
		return
	}
	target, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.EscapedPath(), PathPrefix+"/"), "/")
	if name, err := url.PathUnescape(target); err != nil || !strings.EqualFold(name, c.node.DNSName) {
		writeError(w, http.StatusConflict, "connected to "+c.node.Name+", not "+target)
		return
	}
	rest = "/" + rest
	if rest == "/events" {
		m.serveEvents(w, r, c)
		return
	}
	// The body is signed, so it is read whole (API bodies are small).
	var body []byte
	if r.Body != nil {
		b, err := io.ReadAll(io.LimitReader(r.Body, maxRelayBody+1))
		if err != nil || len(b) > maxRelayBody {
			writeError(w, http.StatusRequestEntityTooLarge, "request too large")
			return
		}
		body = b
		r.Body = io.NopCloser(bytes.NewReader(b))
	}
	m.mu.Lock()
	status, epoch, host := c.status, c.epoch, c.host
	m.mu.Unlock()
	if status != Open {
		// Until the event stream has reconnected to a daemon that proved
		// itself, nothing is relayed.
		writeError(w, http.StatusServiceUnavailable, c.node.Name+" is reconnecting")
		return
	}
	r, release := Bind(r, c.ctx)
	defer release()
	var challenge string
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "https"
			pr.Out.URL.Host = host
			pr.Out.URL.RawPath = "/api" + rest
			pr.Out.URL.Path, _ = url.PathUnescape(pr.Out.URL.RawPath)
			pr.Out.Host = host
			for _, h := range []string{"Cookie", "Authorization", "Origin", "Referer"} {
				pr.Out.Header.Del(h)
			}
			h := peerHeader(&c.cred, epoch, pr.Out.Method, pr.Out.URL.RequestURI(), body)
			challenge = share.Challenge(h)
			maps.Copy(pr.Out.Header, h)
		},
		Transport:     c.peerTr,
		FlushInterval: -1,
		ModifyResponse: func(res *http.Response) error {
			// Every reply, WebSocket upgrades included, must come from the
			// daemon holding the key. A refusal from the guard carries no
			// proof; its body is not passed on, since this daemon would
			// prove it to its own client as if it were its reply.
			if _, ok := c.cred.Proven(challenge, res.Header); !ok {
				switch res.StatusCode {
				case http.StatusUnauthorized:
					return errPeerRefused
				case http.StatusForbidden:
					return errPeerRejected
				}
				return errUnverified
			}
			if res.StatusCode != http.StatusSwitchingProtocols {
				if res.ContentLength > maxRelayReply {
					return errReplyTooLarge
				}
				res.Body = newCappedBody(res.Body)
			}
			sanitizeRelayed(res.Header)
			// The proxy adds the reply's headers to those set here, so
			// this daemon's copy of a header the reply has goes.
			w.Header().Del("X-Content-Type-Options")
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, errUnverified) {
				writeError(w, http.StatusBadGateway, friendly(c.node.Name, err))
				return
			}
			if errors.Is(err, errPeerRefused) {
				writeError(w, http.StatusBadGateway, c.node.Name+" refused the request; pair with it again if this continues")
				return
			}
			if errors.Is(err, errReplyTooLarge) {
				writeError(w, http.StatusBadGateway, errReplyTooLarge.Error())
				return
			}
			if errors.Is(err, errPeerRejected) {
				writeError(w, http.StatusBadGateway, c.node.Name+" rejected the request; it may be reconnecting, or the two computers' clocks differ")
				return
			}
			writeError(w, http.StatusBadGateway, c.node.Name+" is not reachable")
		},
	}
	rp.ServeHTTP(w, r)
}

// serveEvents streams the remote state with the connection's Info added as
// "remote", and closes once this connection ends.
func (m *Manager) serveEvents(w http.ResponseWriter, r *http.Request, c *conn) {
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	defer ws.CloseNow()
	ctx := ws.CloseRead(r.Context())
	ch := m.Subscribe()
	defer m.Unsubscribe(ch)
	send := func() bool {
		data := m.wrapped(c)
		if data == nil {
			_ = ws.Close(websocket.StatusNormalClosure, "disconnected")
			return false
		}
		wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		return ws.Write(wctx, websocket.MessageText, data) == nil
	}
	if !send() {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ch:
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(250 * time.Millisecond):
		}
		if !send() {
			return
		}
	}
}

func (m *Manager) wrapped(c *conn) []byte {
	m.mu.Lock()
	if m.c != c {
		m.mu.Unlock()
		return nil
	}
	info := c.infoLocked()
	state := c.state
	m.mu.Unlock()
	var obj map[string]json.RawMessage
	if state != nil {
		_ = json.Unmarshal(state, &obj)
	}
	if obj == nil {
		obj = map[string]json.RawMessage{} // a state that is not an object
	}
	raw, err := json.Marshal(info)
	if err != nil {
		return nil
	}
	obj["remote"] = raw
	data, err := json.Marshal(obj)
	if err != nil {
		return nil
	}
	return data
}

// UntrustedCSP is the Content-Security-Policy for content the dashboard's
// origin serves but did not write: project icons and every reply relayed
// from another computer. Such content renders as an image or a page but
// never runs script, loads anything or acts on the dashboard's origin.
const UntrustedCSP = "default-src 'none'; style-src 'unsafe-inline'; img-src data:; sandbox"

// sanitizeRelayed makes a reply from another computer safe to serve on the
// dashboard's origin. That computer is trusted to run servers, not to run
// script here: whatever it sends (an icon that is really HTML, a page it
// links to) is sandboxed, cannot set cookies or site data, and cannot
// redirect or preload. The proof headers stay between the two daemons.
func sanitizeRelayed(h http.Header) {
	for _, k := range []string{share.HeaderProof, share.HeaderEpoch, "Set-Cookie", "Clear-Site-Data", "Refresh", "Location", "Link", "Content-Security-Policy-Report-Only"} {
		h.Del(k)
	}
	h.Set("Content-Security-Policy", UntrustedCSP)
	h.Set("X-Content-Type-Options", "nosniff")
}
