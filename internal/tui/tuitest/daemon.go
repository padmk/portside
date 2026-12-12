// Package tuitest serves signed replies to terminal UI tests.
package tuitest

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/coder/websocket"

	"github.com/padmk/portside/internal/api"
	"github.com/padmk/portside/internal/app"
	"github.com/padmk/portside/internal/client"
	"github.com/padmk/portside/internal/paths"
	"github.com/padmk/portside/internal/signing"
)

// Daemon starts an isolated test daemon. Requests other than health go
// to handle (a JSON reply or raw string) or stream (a WebSocket).
func Daemon(t *testing.T, handle func(*http.Request) (int, any), stream func(*http.Request, *websocket.Conn)) *client.Client {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(app.Env("STATE_DIR"), dir)
	t.Setenv(app.Env("CONFIG"), filepath.Join(dir, "none.toml"))
	token, epoch := signing.RandomHex(32), signing.NewEpoch()
	if err := os.WriteFile(filepath.Join(dir, paths.TokenName), []byte(token+"\n"), paths.FileMode); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if stream != nil && r.Header.Get("Upgrade") == "websocket" {
			signing.Prove(w.Header(), r.Header, token, epoch)
			ws, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer ws.CloseNow()
			stream(r.WithContext(ws.CloseRead(t.Context())), ws)
			return
		}
		var reply any
		status := http.StatusOK
		switch {
		case r.URL.Path == "/api/health":
			reply = api.Daemon{App: app.ID, Name: app.Name, Version: "test", PID: 1, API: api.APIVersion}
		case handle != nil:
			status, reply = handle(r)
		default:
			http.NotFound(w, r)
			return
		}
		var body []byte
		if raw, ok := reply.(string); ok {
			body = []byte(raw)
		} else {
			body, _ = json.Marshal(reply)
			w.Header().Set("Content-Type", "application/json")
		}
		signing.ProveReply(w.Header(), r.Header, token, epoch, status, body)
		w.WriteHeader(status)
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return client.New(srv.Listener.Addr().(*net.TCPAddr).Port)
}
