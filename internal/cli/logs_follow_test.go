package cli

import (
	"bytes"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/padmk/portside/internal/app"
	"github.com/padmk/portside/internal/docker"
	"github.com/padmk/portside/internal/paths"
	"github.com/padmk/portside/internal/server"
	"github.com/padmk/portside/internal/signing"
)

// roundTripFunc answers the client's requests in place of the daemon.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// logSocket is the connection of an upgraded log WebSocket: it yields the
// frames in Reader and drops what the client writes.
type logSocket struct{ *bytes.Reader }

func (s logSocket) Write(data []byte) (int, error) { return len(data), nil }
func (s logSocket) Close() error                   { return nil }

// logs -f follows a container whose details cannot be read (inspect fails)
// as long as its log stream can be opened.
func TestLogsFollowDoesNotNeedContainerDetails(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(app.Env("PORT"), "17999")
	t.Setenv(app.Env("STATE_DIR"), dir)
	token, epoch := signing.RandomHex(32), signing.NewEpoch()
	if err := os.WriteFile(filepath.Join(dir, paths.TokenName), []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot, err := json.Marshal(server.State{Docker: docker.State{
		Status: docker.Ready, Containers: []docker.Container{{Name: "db", ID: "db-id"}},
	}})
	if err != nil {
		t.Fatal(err)
	}

	const line = "ready to accept connections\n"
	oldTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = oldTransport })
	http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "127.0.0.1:17999" {
			return nil, fmt.Errorf("unexpected host %s", r.URL.Host)
		}
		h := make(http.Header)
		status := http.StatusOK
		var data []byte
		switch r.URL.Path {
		case "/api/health":
			data, _ = json.Marshal(server.Health{App: app.ID, Version: app.Version, PID: 4242})
		case "/api/state":
			data = snapshot
		case "/api/containers/db":
			status, data = http.StatusBadRequest, []byte(`{"error":"inspect unavailable"}`)
		case "/api/containers/db/logs":
			h.Set("Connection", "Upgrade")
			h.Set("Upgrade", "websocket")
			challenge := r.Header.Get("Sec-WebSocket-Key")
			accept := sha1.Sum([]byte(challenge + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
			h.Set("Sec-WebSocket-Accept", base64.StdEncoding.EncodeToString(accept[:]))
			signing.Prove(h, r.Header, token, epoch)
			frame := append([]byte{0x82, byte(len(line))}, line...)
			return &http.Response{StatusCode: http.StatusSwitchingProtocols, Header: h,
				Body: logSocket{bytes.NewReader(frame)}, Request: r}, nil
		default:
			return nil, fmt.Errorf("unexpected path %s", r.URL.Path)
		}
		signing.ProveReply(h, r.Header, token, epoch, status, data)
		return &http.Response{StatusCode: status, Status: strconv.Itoa(status), Header: h,
			Body: io.NopCloser(bytes.NewReader(data)), Request: r}, nil
	})
	e, out, _ := testEnv(filepath.Join(dir, "config.toml"))
	if err := cmdLogs(e, []string{"-f", "db"}); err != nil {
		t.Fatalf("following available logs failed: %v", err)
	}
	if !strings.Contains(out.String(), line) {
		t.Fatalf("missing log output: %q", out.String())
	}
}
