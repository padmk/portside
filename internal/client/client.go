// Package client talks to a running daemon and starts one when needed.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/coder/websocket"

	"github.com/padmk/portside/internal/api"
	"github.com/padmk/portside/internal/app"
	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/paths"
	"github.com/padmk/portside/internal/remote"
	"github.com/padmk/portside/internal/service"
	"github.com/padmk/portside/internal/shellenv"
	"github.com/padmk/portside/internal/signing"
	"github.com/padmk/portside/internal/stopmark"
)

// Client is an HTTP client bound to the daemon's port. It is safe for
// concurrent use: the daemon's address, which follows a daemon that moved
// to another port, and the epoch it proved change together under one lock.
type Client struct {
	http *http.Client
	// peer is the DNS name of the connected computer that API requests go
	// to, through this daemon; empty for this computer.
	peer string
	// at is the daemon's address and proven epoch, shared by the copies
	// On makes.
	at *address
}

// address is where the daemon answers and the epoch it last proved there.
type address struct {
	mu    sync.Mutex
	port  int
	base  string
	epoch string
}

// Port returns the daemon's port.
func (c *Client) Port() int {
	c.at.mu.Lock()
	defer c.at.mu.Unlock()
	return c.at.port
}

// Base returns the daemon's base URL, such as http://127.0.0.1:7878.
func (c *Client) Base() string {
	c.at.mu.Lock()
	defer c.at.mu.Unlock()
	return c.at.base
}

// moveTo points the client at host and port and forgets the proven epoch,
// which belongs to the old address.
func (c *Client) moveTo(host string, port int) {
	c.at.mu.Lock()
	c.at.port, c.at.base, c.at.epoch = port, "http://"+net.JoinHostPort(host, strconv.Itoa(port)), ""
	c.at.mu.Unlock()
}

// Path returns where the daemon serves an API path: the path itself, or
// the same path on the connected computer for a client made by On.
func (c *Client) Path(p string) string {
	if c.peer == "" || !strings.HasPrefix(p, "/api/") {
		return p
	}
	return "/api/peer/" + url.PathEscape(c.peer) + strings.TrimPrefix(p, "/api")
}

// WebSocketURL returns the ws:// URL of an API path, routed as Path does.
func (c *Client) WebSocketURL(p string) string {
	return "ws://127.0.0.1:" + strconv.Itoa(c.Port()) + c.Path(p)
}

// Connection is this daemon's connection to another computer, as
// GET /api/remote reports it.
type Connection struct{ remote.Info }

// Is reports whether name is the connected computer's name, DNS label or
// DNS name.
func (cn *Connection) Is(name string) bool {
	name = strings.TrimSuffix(strings.TrimSpace(name), ".")
	return strings.EqualFold(name, cn.Peer.Name) || strings.EqualFold(name, cn.Peer.Label) || strings.EqualFold(name, cn.Peer.DNSName)
}

// LocalURL returns how this computer opens a URL of the connected
// computer's server: at the local port its port is forwarded to, else
// through this daemon's proxy at <server>.<computer>.localhost.
//
// The other computer supplies the URL, so only its scheme (http or https),
// port, path and query are used; the host is always this computer's, and a
// server name that is not a valid host label gets no URL.
func (cn *Connection) LocalURL(server, raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	u.User, u.Fragment = nil, ""
	port, _ := strconv.Atoi(u.Port())
	if port == 0 {
		port = map[string]int{"http": 80, "https": 443}[u.Scheme]
	}
	for _, m := range cn.Mirrors {
		if m.Port == port && m.State == "mirrored" {
			local := port
			if m.Local > 0 {
				local = m.Local
			}
			u.Host = net.JoinHostPort("localhost", strconv.Itoa(local))
			return u.String()
		}
	}
	if config.ValidName(server) != nil {
		return ""
	}
	u.Scheme = "http"
	u.Host = server + "." + cn.Peer.Label + ".localhost:" + strconv.Itoa(cn.LocalPort)
	return u.String()
}

// On returns a client whose API requests go to the connected computer
// called name (its name, DNS label or DNS name), relayed by this daemon,
// and the connection. It fails when this daemon is not connected to that
// computer.
func (c *Client) On(ctx context.Context, name string) (*Client, *Connection, error) {
	var ov api.RemoteOverview
	if err := c.Do(ctx, http.MethodGet, "/api/remote", nil, &ov); err != nil {
		return nil, nil, err
	}
	var cn *Connection
	if ov.Connection != nil {
		cn = &Connection{*ov.Connection}
	}
	switch {
	case cn == nil:
		return nil, nil, fmt.Errorf("not connected to %s; connect first with `%s connect %s`", name, app.ID, name)
	case !cn.Is(name):
		return nil, nil, fmt.Errorf("connected to %s, not %s; switch with `%s connect %s`", cn.Peer.Name, name, app.ID, name)
	}
	on := *c
	on.peer = cn.Peer.DNSName
	return &on, cn, nil
}

// The client reads the token on every request, so a daemon started after the
// client still works.
func tokenFile() string { return filepath.Join(paths.StateDir(), paths.TokenName) }
func hostFile() string  { return filepath.Join(paths.StateDir(), paths.DashboardHostName) }

// Token returns the daemon's API token, or "" if the daemon never ran.
func (c *Client) Token() string {
	b, err := os.ReadFile(tokenFile())
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// ErrUnverified means that what answers on the daemon's port could not prove
// it holds this account's token, so nothing signed is sent to it: another
// program holds the port, or this account's daemon whose token file changed
// while it ran.
var ErrUnverified = errors.New("cannot prove it is this account's daemon")

// Unverified is the error for a daemon that did not prove itself.
func (c *Client) Unverified() error {
	return fmt.Errorf("refusing to talk to port %d: what answers there %w (another program holds the port, or this daemon's token file changed while it ran; `%s daemon restart` replaces this state directory's own daemon, and `%s doctor` tells which)", c.Port(), ErrUnverified, app.ID, app.ID)
}

// refused is the message for a request refused without a proof: the
// daemon's own refusals of a signature carry none, and neither does a
// reply from a program that is not the daemon.
func (c *Client) refused() string {
	return fmt.Sprintf("the daemon on port %d refused this request's signature (`%s daemon restart` starts it afresh)", c.Port(), app.ID)
}

func (c *Client) epoch() string {
	c.at.mu.Lock()
	defer c.at.mu.Unlock()
	return c.at.epoch
}

// setEpoch records e as proven by the daemon at base; a client that moved
// since keeps what it knows of its new address.
func (c *Client) setEpoch(base, e string) {
	c.at.mu.Lock()
	if c.at.base == base {
		c.at.epoch = e
	}
	c.at.mu.Unlock()
}

// Ping asks this computer's daemon (also for a client made by On) for its
// identity with a fresh challenge, or fails if none answers. It checks the
// proof that the daemon holds the token: Verified tells whether what
// answers proved itself, and the proven epoch is kept for signing.
func (c *Client) Ping(ctx context.Context) (Health, error) {
	ctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	var h Health
	base := c.Base()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/health", nil)
	if err != nil {
		return h, err
	}
	challenge := signing.Challenge(req.Header)
	resp, err := c.http.Do(req)
	if err != nil {
		return h, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return h, err
	}
	if resp.StatusCode != http.StatusOK {
		return h, &APIError{Status: resp.StatusCode, Msg: fmt.Sprintf("GET /api/health: %s", resp.Status), Body: data}
	}
	if err := json.Unmarshal(data, &h); err != nil || h.App != app.ID {
		return h, fmt.Errorf("port %d is used by another program, not %s", c.Port(), app.Name)
	}
	epoch, ok := signing.ProvenReply(c.Token(), challenge, resp.Header, resp.StatusCode, data)
	if !ok {
		c.setEpoch(base, "")
		return h, nil
	}
	h.Verified = true
	c.setEpoch(base, epoch)
	return h, nil
}

// proven returns the epoch to sign for, after a handshake when none is
// known. It fails without sending anything signed when the daemon cannot
// prove itself.
func (c *Client) proven(ctx context.Context) (string, error) {
	if e := c.epoch(); e != "" {
		return e, nil
	}
	h, err := c.Ping(ctx)
	if err != nil {
		return "", err
	}
	if !h.Verified {
		return "", c.Unverified()
	}
	return c.epoch(), nil
}

// renewed repeats the handshake after the daemon refused a request signed
// for epoch, and reports whether it proved a new epoch (it restarted), so
// the request is worth sending again.
func (c *Client) renewed(ctx context.Context, epoch string) bool {
	c.setEpoch(c.Base(), "")
	h, err := c.Ping(ctx)
	return err == nil && h.Verified && c.epoch() != epoch
}

// signed adds the signature and a fresh challenge for a request to h and
// returns the challenge. uri is the request URI as sent on the wire. The
// token itself is never sent.
func (c *Client) signed(h http.Header, method, uri string, body []byte, epoch string) string {
	signing.Sign(h, c.Token(), method, uri, body, epoch)
	return signing.Challenge(h)
}

// DialWebSocket opens a signed WebSocket to an API path, routed as Path does.
func (c *Client) DialWebSocket(ctx context.Context, p string) (*websocket.Conn, error) {
	raw := c.WebSocketURL(p)
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	for retried := false; ; retried = true {
		epoch, err := c.proven(ctx)
		if err != nil {
			return nil, err
		}
		h := http.Header{}
		challenge := c.signed(h, http.MethodGet, u.RequestURI(), nil, epoch)
		ws, resp, err := websocket.Dial(ctx, raw, &websocket.DialOptions{HTTPClient: c.http, HTTPHeader: h}) //nolint:bodyclose // Dial closes the response body itself
		if err != nil {
			if resp != nil && resp.StatusCode == http.StatusUnauthorized && !retried && c.renewed(ctx, epoch) {
				continue
			}
			return nil, err
		}
		if _, ok := signing.Proven(c.Token(), challenge, resp.Header); !ok {
			ws.CloseNow()
			c.setEpoch(c.Base(), "")
			return nil, c.Unverified()
		}
		return ws, nil
	}
}

// DashboardURL returns the dashboard's address for the daemon on port; a
// browser signs in there through `open`.
func DashboardURL(port int) string {
	host := "127.0.0.1"
	if b, err := os.ReadFile(hostFile()); err == nil {
		if h := strings.TrimSpace(string(b)); strings.HasSuffix(h, ".localhost") {
			host = h
		}
	}
	return "http://" + net.JoinHostPort(host, strconv.Itoa(port))
}

// New returns a client for the daemon on port. It dials IPv4 loopback by
// address, never a name that could resolve to another listener.
func New(port int) *Client { return NewAt("127.0.0.1", port) }

// NewAt returns a client for the daemon on port at the loopback address
// host, such as "::1" for a check of the daemon's IPv6 listener.
func NewAt(host string, port int) *Client {
	c := &Client{
		// A redirect is the reply to check, never followed: following it
		// would send the request, signed and with its body, to wherever an
		// unproven listener points before its reply is checked.
		http: &http.Client{Timeout: 0, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		at:   &address{},
	}
	c.moveTo(host, port)
	return c
}

// APIError is an error response from the daemon. Retryable marks a
// refusal the same request may get past when repeated in a moment.
type APIError struct {
	Status    int
	Msg       string
	Code      string
	Retryable bool
	Body      json.RawMessage
}

func (e *APIError) Error() string { return e.Msg }

// The codes the daemon puts on a refusal, in an error reply and on a bulk
// result: CodeBusy with retryable (the server or the daemon is in the middle
// of another change), CodePortBusy (another process holds the server's
// port) and CodeNotSaved (the server stopped, but the daemon could not save
// that it should stay stopped).
const (
	CodeBusy     = "busy"
	CodePortBusy = "port_busy"
	CodeNotSaved = "not_saved"
)

// Code is the daemon's code on err, "" for an error that carries none.
func Code(err error) string {
	var e *APIError
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

// AnswerGrace is how long past a waiting request's own timeout its caller
// waits for the daemon's answer, which says how far the wait got.
const AnswerGrace = 5 * time.Second

// Waiting is ctx bounded for a request that asks the daemon to wait up to
// timeout (a start until ready): the request's deadline is that wait and
// AnswerGrace.
func Waiting(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, timeout+AnswerGrace)
}

// retriedWait bounds a request sent again, after a refused connection or a
// refused epoch, whose caller gave no deadline: the daemon that answers
// now restarted moments ago and may stall. Callers that wait longer on
// purpose (a start until ready) give their own deadline.
var retriedWait = 3 * time.Minute

// Do sends a signed request with an optional JSON body and decodes a JSON
// response into out. The daemon must have proved itself first, and its
// reply must carry a proof as well; a request refused for an old epoch is
// sent again once after a new handshake. A request sent again carries a
// deadline: ctx's, or retriedWait.
func (c *Client) Do(ctx context.Context, method, path string, body, out any) error {
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return err
		}
	}
	reqCtx, cancel := ctx, context.CancelFunc(func() {})
	defer func() { cancel() }()
	again := func() {
		if _, ok := reqCtx.Deadline(); !ok {
			reqCtx, cancel = context.WithTimeout(ctx, retriedWait)
		}
	}
	var restart time.Time // the deadline of the wait for a restarting daemon
	for retried := false; ; {
		epoch, err := c.proven(reqCtx)
		if err != nil {
			if c.awaitRestart(reqCtx, err, &restart) {
				again()
				continue
			}
			return err
		}
		base := c.Base()
		req, err := http.NewRequestWithContext(reqCtx, method, base+c.Path(path), bytes.NewReader(payload))
		if err != nil {
			return err
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		challenge := c.signed(req.Header, method, req.URL.RequestURI(), payload, epoch)
		resp, err := c.http.Do(req)
		if err != nil {
			if c.awaitRestart(reqCtx, err, &restart) {
				again()
				continue
			}
			return err
		}
		data, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return err
		}
		if _, ok := signing.ProvenReply(c.Token(), challenge, resp.Header, resp.StatusCode, data); !ok && resp.StatusCode == http.StatusUnauthorized {
			if !retried && c.renewed(reqCtx, epoch) {
				retried = true
				again()
				continue
			}
			// Whatever answered did not prove itself, so its words are not shown.
			return &APIError{Status: resp.StatusCode, Msg: c.refused()}
		} else if !ok {
			c.setEpoch(base, "")
			return c.Unverified()
		}
		err = decodeReply(resp, data, method, path, out)
		if c.peer == "" {
			err = c.explainMissingRoute(reqCtx, err)
		}
		return err
	}
}

// restartWait bounds how long a request waits for this computer's daemon
// while it holds the state lock and its port refuses connections: it
// restarts, or still starts. The port is closed for that gap.
const restartWait = 10 * time.Second

// awaitRestart reports whether a request that failed with err is tried
// again: the connection to this computer's daemon was refused while a
// daemon holds the state lock, and the wait, whose deadline the first
// refusal sets in *deadline, has time left. It pauses before it reports
// true, and follows the port the daemon records.
func (c *Client) awaitRestart(ctx context.Context, err error, deadline *time.Time) bool {
	if c.peer != "" || !errors.Is(err, syscall.ECONNREFUSED) || !DaemonRunning() {
		return false
	}
	if deadline.IsZero() {
		*deadline = time.Now().Add(restartWait)
	}
	left := time.Until(*deadline)
	if left <= 0 {
		return false
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(min(200*time.Millisecond, left)):
	}
	c.follow()
	return true
}

// handoverWait bounds how long a refused connection is tried again while no
// daemon holds the state lock: a restart leaves a gap between the old
// daemon's exit and the new one taking the lock (0.12 s observed with
// `daemon restart` on macOS), after which awaitRestart takes over.
const handoverWait = time.Second

// retryWaits are the deadlines of one call's waits for a restarting
// daemon, each set by the first refusal it covers.
type retryWaits struct{ restart, handover time.Time }

// awaitDaemon is awaitRestart that also bridges the handover between two
// daemons, when no daemon holds the lock, for up to handoverWait. Running
// uses it, so a read-only caller does not take that gap for a missing
// daemon; requests and Ensure fail or start a daemon at once.
func (c *Client) awaitDaemon(ctx context.Context, err error, w *retryWaits) bool {
	if c.awaitRestart(ctx, err, &w.restart) {
		return true
	}
	if c.peer != "" || !errors.Is(err, syscall.ECONNREFUSED) || DaemonRunning() {
		return false
	}
	if w.handover.IsZero() {
		w.handover = time.Now().Add(handoverWait)
	}
	left := time.Until(w.handover)
	if left <= 0 {
		return false
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(min(100*time.Millisecond, left)):
	}
	c.follow()
	return true
}

// explainMissingRoute turns the daemon's answer for a route it does not
// know into a hint when the daemon is another version than this command,
// as after an update that has not restarted it yet.
func (c *Client) explainMissingRoute(ctx context.Context, err error) error {
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound || apiErr.Msg != "no such endpoint" {
		return err
	}
	h, herr := c.Ping(ctx)
	if herr != nil || h.Version == "" || h.Version == app.Version {
		return err
	}
	apiErr.Msg = fmt.Sprintf("the running daemon is version %s and does not know this command (%s); run `%s daemon restart` to update it", h.Version, app.Version, app.ID)
	return apiErr
}

func decodeReply(resp *http.Response, data []byte, method, path string, out any) error {
	if resp.StatusCode >= 400 {
		var e api.Error
		_ = json.Unmarshal(data, &e)
		if e.Error == "" {
			e.Error = fmt.Sprintf("%s %s: %s", method, path, resp.Status)
		}
		return &APIError{Status: resp.StatusCode, Msg: e.Error, Code: e.Code, Retryable: e.Retryable, Body: data}
	}
	if out == nil {
		return nil
	}
	if w, ok := out.(io.Writer); ok {
		_, err := w.Write(data)
		return err
	}
	return json.Unmarshal(data, out)
}

// Health is the daemon's identity. Verified is true when it proved that
// it holds this account's token; only then does the client send it signed
// requests.
type Health struct {
	api.Daemon
	Verified bool `json:"-"`
}

// LivePort returns the port recorded by a running daemon, or 0.
func LivePort() int {
	b, err := os.ReadFile(filepath.Join(paths.StateDir(), paths.PortName))
	if err != nil {
		return 0
	}
	p, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return p
}

// ErrNotRunning means no daemon answered and none was started.
var ErrNotRunning = errors.New("daemon is not running")

// ErrSandboxed means no daemon answered and none was started because the
// caller runs in an agent's sandbox: a daemon started there would inherit
// the sandbox's file and network limits, and every server it starts too.
var ErrSandboxed = errors.New("not starting the daemon from inside a sandbox")

// sandboxEnv are variables that agent sandboxes set for the commands they
// run: Codex sets CODEX_SANDBOX (seatbelt on macOS) and
// CODEX_SANDBOX_NETWORK_DISABLED, Claude Code's sandbox SANDBOX_RUNTIME.
var sandboxEnv = []string{"CODEX_SANDBOX", "CODEX_SANDBOX_NETWORK_DISABLED", "SANDBOX_RUNTIME"}

// Sandboxed reports whether this process appears to run in an agent's sandbox.
func Sandboxed() bool {
	for _, k := range sandboxEnv {
		if os.Getenv(k) != "" {
			return true
		}
	}
	return false
}

// sandboxedError explains why no daemon is started from a sandbox. When
// this account's daemon runs (it holds the state lock) the sandbox keeps
// this process from reaching it.
func sandboxedError(port int) error {
	if DaemonRunning() {
		return fmt.Errorf("cannot reach the %s daemon from this sandbox: it runs, but connections to 127.0.0.1:%d are blocked here; allow local network access for this command or run it outside the sandbox (%w)", app.Name, port, ErrSandboxed)
	}
	return fmt.Errorf("no %s daemon answers on port %d, and %w (it would inherit the sandbox); if one runs, the sandbox blocks local connections, so allow them; otherwise run `%s daemon start` in a normal terminal or open the %s app, then try again", app.Name, port, ErrSandboxed, app.ID, app.Name)
}

// DaemonRunning reports whether a daemon holds this state directory's lock.
func DaemonRunning() bool {
	return paths.LockHeld(filepath.Join(paths.StateDir(), paths.LockName))
}

// follow points the client at the port a daemon recorded, when that differs
// from its own: a daemon whose default port was taken listens on another.
func (c *Client) follow() {
	p := LivePort()
	if p <= 0 {
		return
	}
	c.at.mu.Lock()
	defer c.at.mu.Unlock()
	if p == c.at.port {
		return
	}
	host := "127.0.0.1"
	if u, err := url.Parse(c.at.base); err == nil && u.Hostname() != "" {
		host = u.Hostname()
	}
	c.at.port, c.at.base, c.at.epoch = p, "http://"+net.JoinHostPort(host, strconv.Itoa(p)), ""
}

// Running makes sure a daemon that already runs answers and proves itself,
// and never starts one. It follows the port a running daemon recorded, and
// a refused connection while a daemon restarts or hands over is tried
// again within bounded waits (awaitDaemon). It returns an error
// wrapping ErrNotRunning when nothing listens.
func (c *Client) Running(ctx context.Context) (Health, error) {
	h, err := c.Ping(ctx)
	for waits := (retryWaits{}); err != nil && c.awaitDaemon(ctx, err, &waits); {
		h, err = c.Ping(ctx)
	}
	if err != nil && LivePort() > 0 && LivePort() != c.Port() {
		c.follow()
		h, err = c.Ping(ctx)
	}
	var opErr *net.OpError
	switch {
	case err != nil && errors.As(err, &opErr) && opErr.Op == "dial":
		return h, fmt.Errorf("no daemon answers on port %d: %w", c.Port(), ErrNotRunning)
	case err != nil:
		return h, err
	case !h.Verified:
		return h, c.Unverified()
	}
	return h, nil
}

// Ensure makes sure a daemon answers and proves itself, starting one in the
// background if none answers. When what answers cannot prove itself, it
// returns its claimed identity and an error wrapping ErrUnverified. When
// another program, or another account's daemon, holds the port and no
// daemon of this account runs, it starts one anyway: a daemon without a
// configured port then listens on another port, which the client follows.
// It starts none while this product of this account holds the port (a
// daemon with another state directory), and says which one.
func (c *Client) Ensure(ctx context.Context) (Health, error) {
	return c.ensure(ctx, stopmark.ClearForStart)
}

// EnsureRestarted finishes a restart that already cleared the old marker.
// A later stop must survive even if it arrives during the port probes.
func (c *Client) EnsureRestarted(ctx context.Context) (Health, error) {
	return c.ensure(ctx, stopmark.CheckRestart)
}

func (c *Client) ensure(ctx context.Context, beforeLaunch func() error) (Health, error) {
	h, err := c.Ping(ctx)
	// A daemon that restarts holds the lock while its port is closed: it is
	// waited for, not started again.
	for restart := (time.Time{}); err != nil && c.awaitRestart(ctx, err, &restart); {
		h, err = c.Ping(ctx)
	}
	if err == nil && h.Verified {
		return h, nil
	}
	var apiErr *APIError
	foreign := err == nil || errors.As(err, &apiErr) || (h.App != "" && h.App != app.ID)
	var held error
	if foreign {
		if err == nil {
			err = c.Unverified()
		}
		if DaemonRunning() {
			return h, err
		}
		// This product of this account, such as a daemon with another state
		// directory, keeps its port: a daemon started now would refuse it.
		if ph := PortHolder(ctx, c.Port()); ph.Own {
			return h, errors.New(ph.Refusal(c.Port()))
		}
		held = err
	}
	if Sandboxed() {
		if held != nil {
			return h, fmt.Errorf("%w; %w", held, sandboxedError(c.Port()))
		}
		return h, sandboxedError(c.Port())
	}
	// A request that ended neither ends a deliberate stop nor starts a daemon.
	if ctx.Err() != nil {
		return h, fmt.Errorf("starting daemon: %w", ctx.Err())
	}
	if err := beforeLaunch(); err != nil {
		return h, err
	}
	exited, err := launchDaemon(ctx)
	if err != nil {
		return h, fmt.Errorf("starting daemon: %w", err)
	}
	failed := fmt.Errorf("daemon did not come up; `%s daemon logs` shows why", app.ID)
	if held != nil {
		failed = fmt.Errorf("%w; the daemon could not start (`%s daemon logs` shows why)", held, app.ID)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			// The daemon may still come up; the caller no longer waits.
			return h, fmt.Errorf("waiting for the daemon to start: %w", ctx.Err())
		case <-time.After(150 * time.Millisecond):
		}
		c.follow()
		if h, err = c.Ping(ctx); err == nil {
			if h.Verified {
				return h, nil
			}
			// What held the port before still does; the new daemon has not
			// reported its own port yet.
			if held == nil {
				return h, c.Unverified()
			}
		}
		select {
		case err := <-exited:
			// A daemon that lost the lock to another one exits cleanly and
			// the other answers soon; any other exit is a failed start.
			if err != nil {
				return h, fmt.Errorf("%w (%w)", failed, err)
			}
			exited = nil
		default:
		}
	}
	return h, failed
}

// launchDaemon is startDaemon; tests replace it, so no test starts a
// daemon process from the test binary.
var launchDaemon = startDaemon

// startDaemon starts a daemon for the current settings: through the login
// service when it runs that daemon, else on macOS as a launchd job of its
// own, else as a detached child process. The channel delivers the daemon's
// exit (nil for a clean exit); it is nil when the login service or another
// client started the daemon.
func startDaemon(ctx context.Context) (<-chan error, error) {
	if service.Owns(paths.ConfigFile()) && service.Start() == nil {
		return nil, nil
	}
	exited, err := service.StartOnDemand(ctx, shellenv.StartEnviron())
	switch {
	case err == nil:
		return exited, nil
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case errors.Is(err, service.ErrNoOnDemand):
		err = nil
	}
	return spawnDaemon(err)
}

// spawnDaemon starts `<self> daemon` detached from the terminal, logging to
// the daemon log file, also why launchd did not start it (refused; nil where
// it never does).
func spawnDaemon(refused error) (<-chan error, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	if err := os.MkdirAll(paths.StateDir(), paths.DirMode); err != nil {
		return nil, err
	}
	logf, err := os.OpenFile(paths.DaemonLog(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, paths.FileMode)
	if err != nil {
		return nil, err
	}
	defer logf.Close()
	if refused != nil {
		log.New(logf, "", log.LstdFlags).Printf("started by a command, not by launchd (%v): tools that end what a session started also end this daemon and its servers", refused)
	}
	cmd := exec.Command(exe, "daemon")
	cmd.Stdout = logf
	cmd.Stderr = logf
	cmd.Stdin = nil
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	// Waiting reaps the child if it exits while this process still runs.
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	return exited, nil
}
