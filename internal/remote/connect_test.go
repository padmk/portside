package remote

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/padmk/portside/internal/app"
	"github.com/padmk/portside/internal/share"
	"github.com/padmk/portside/internal/signing"
	"github.com/padmk/portside/internal/tailnet"
)

func TestFindPortProbesOnlyResponsivePreferredPort(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, _ := connected(t)
		var calls atomic.Int32
		tr := roundTrip(func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			time.Sleep(30 * time.Millisecond)
			return helloReply(r), nil
		})
		for _, want := range []int{app.DefaultPort, 9001} {
			m.known[devbox.DNSName] = want
			calls.Store(0)
			port, _, _, err := m.findPort(t.Context(), tr, devbox, nil)
			synctest.Wait()
			if err != nil || port != want || calls.Load() != 1 {
				t.Errorf("preferred port %d: port=%d, err=%v, probes=%d, want one", want, port, err, calls.Load())
			}
		}
	})
}

func helloReply(r *http.Request) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Request: r,
		Body: io.NopCloser(strings.NewReader(`{"app":"` + app.ID + `"}`))}
}

func TestFindPortSlowPreferredPort(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, _ := connected(t)
		start := time.Now()
		var fallback atomic.Bool
		tr := roundTrip(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Port() {
			case strconv.Itoa(app.DefaultPort):
				time.Sleep(time.Second)
			case strconv.Itoa(app.FallbackPorts()[0]):
				fallback.Store(time.Since(start) < time.Second)
			}
			return helloReply(r), nil
		})
		port, _, _, err := m.findPort(t.Context(), tr, devbox, nil)
		if err != nil || port != app.DefaultPort || !fallback.Load() {
			t.Errorf("port=%d, err=%v, probed fallback while waiting=%t", port, err, fallback.Load())
		}
	})
}

func TestFindPortFollowsVerifiedFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, c := connected(t)
		target := app.FallbackPorts()[0]
		epoch := signing.NewEpoch()
		tr := roundTrip(func(r *http.Request) (*http.Response, error) {
			res := helloReply(r)
			if r.URL.Port() == strconv.Itoa(target) {
				res.Header = make(http.Header)
				signing.Prove(res.Header, r.Header, c.cred.Key, epoch)
			}
			return res, nil
		})
		start := time.Now()
		port, _, proven, err := m.findPort(t.Context(), tr, devbox, &c.cred)
		if err != nil || port != target || proven != epoch || m.known[devbox.DNSName] != target {
			t.Fatalf("expected the verified fallback %d, got port %d, err=%v", target, port, err)
		}
		if elapsed := time.Since(start); elapsed != 0 {
			t.Errorf("waited %s to probe after the first port failed", elapsed)
		}
	})
}

func TestPeerUpgradeTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, c := connected(t)
		client, server := net.Pipe()
		defer server.Close()
		c.peerTr = &http.Transport{DialTLSContext: func(context.Context, string, string) (net.Conn, error) {
			return client, nil
		}}
		// The peer reads the request but never answers the upgrade.
		go func() {
			r, err := http.ReadRequest(bufio.NewReader(server))
			if err != nil {
				t.Error(err)
				return
			}
			r.Body.Close()
		}()
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		start := time.Now()
		_, err := c.dialWS(ctx, "/api/events")
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 10*time.Second {
			t.Errorf("stalled upgrade after %s: %v, parent=%v", time.Since(start), err, ctx.Err())
		}
	})
}

// connectManager returns a manager paired with devbox whose Connect reaches
// devbox's daemon through reach, with a transport that never reaches the
// network.
func connectManager(t *testing.T, reach func(port int) (reached, error)) *Manager {
	t.Helper()
	self := tailnet.Node{Name: "mbp", DNSName: "mbp.t.ts.net", UserID: 1}
	m := New(7878, t.TempDir(), tailnet.Preloaded(&tailnet.Status{Self: self, Peers: []tailnet.Node{devbox}}))
	if err := m.tokens.Set(devbox.DNSName, testCred()); err != nil {
		t.Fatal(err)
	}
	ports := make(chan int, 4)
	ports <- 1111
	ports <- 2222
	m.reach = func(context.Context, tailnet.Node, share.Credential) (reached, error) {
		return reach(<-ports)
	}
	t.Cleanup(m.Disconnect)
	return m
}

func offlineTransport() *http.Transport {
	fail := func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("offline") }
	return &http.Transport{DialContext: fail, DialTLSContext: fail}
}

// blockingReach answers port 1111 only once released, any other at once.
func blockingReach(arrived chan<- struct{}, release <-chan struct{}) func(int) (reached, error) {
	return func(port int) (reached, error) {
		if port == 1111 {
			arrived <- struct{}{}
			<-release
		}
		return reached{port: port, tr: offlineTransport(), data: []byte("{}")}, nil
	}
}

// A Disconnect while a Connect still reaches the other computer wins: the
// Connect installs nothing and saves nothing to resume.
func TestDisconnectDuringConnectWins(t *testing.T) {
	arrived, release := make(chan struct{}), make(chan struct{})
	m := connectManager(t, blockingReach(arrived, release))
	done := make(chan error, 1)
	go func() {
		_, err := m.Connect(context.Background(), "devbox")
		done <- err
	}()
	<-arrived
	m.Disconnect()
	close(release)
	select {
	case err := <-done:
		if err == nil {
			t.Error("Connect reported success after the Disconnect")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Connect did not return")
	}
	if info := m.Info(); info != nil {
		t.Errorf("connected after the Disconnect: %+v", info)
	}
	if s, ok := m.store.connection(); ok {
		t.Errorf("the connection is saved for resuming: %+v", s)
	}
}

// Of two overlapping Connects the later one wins, also when the earlier
// one's reply comes last.
func TestLaterConnectWins(t *testing.T) {
	arrived, release := make(chan struct{}), make(chan struct{})
	m := connectManager(t, blockingReach(arrived, release))
	first := make(chan error, 1)
	go func() {
		_, err := m.Connect(context.Background(), "devbox")
		first <- err
	}()
	<-arrived
	if _, err := m.Connect(context.Background(), "devbox"); err != nil {
		t.Fatal(err)
	}
	close(release)
	select {
	case err := <-first:
		if err == nil {
			t.Error("the earlier Connect reported success after the later one")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the earlier Connect did not return")
	}
	m.mu.Lock()
	port := 0
	if m.c != nil {
		port = m.c.port
	}
	m.mu.Unlock()
	if port != 2222 {
		t.Errorf("connected to port %d, want the later Connect's 2222", port)
	}
}
