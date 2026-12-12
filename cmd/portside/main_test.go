package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/padmk/portside/internal/shim"
	"github.com/padmk/portside/internal/shim/core"
	"github.com/padmk/portside/internal/shim/proto"
)

// The test binary is this command when started as the shim or its gate.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && (os.Args[1] == "shim" || os.Args[1] == "shim-gate") {
		main()
	}
	os.Exit(m.Run())
}

const bound = 10 * time.Second

// TestShimEndToEnd starts `portside shim <dir>` as the daemon does and
// drives it over its socket: hello, status, a signal, the end.
func TestShimEndToEnd(t *testing.T) {
	// $TMPDIR, not t.TempDir(): the socket path must stay short.
	root, err := os.MkdirTemp("", "shim")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	dir := filepath.Join(root, "0123456789abcdef")
	spec := shim.Spec{
		Proto: core.Proto, ID: filepath.Base(dir), Server: "web", Launcher: shim.LaunchPlain,
		Argv: []string{"sh", "-c", "echo ready; exec sleep 30"}, Env: []string{"PATH=/usr/bin:/bin"}, Dir: root,
		Cols: 80, Rows: 24, LogDir: filepath.Join(root, "logs"), LogLimit: 1 << 20, Banner: "banner\n",
	}
	for _, d := range []string{dir, spec.LogDir} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	data, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, shim.SpecFile), data, 0o600); err != nil {
		t.Fatal(err)
	}
	lock, err := os.OpenFile(filepath.Join(dir, shim.LockFile), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "shim.log")
	out, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()

	cmd := exec.CommandContext(context.Background(), os.Args[0], "shim", dir)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = lock, out, out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	t.Cleanup(func() {
		select {
		case <-exited:
			return
		default:
		}
		var child shim.Child
		if b, err := os.ReadFile(filepath.Join(dir, shim.ChildFile)); err == nil && json.Unmarshal(b, &child) == nil {
			_ = unix.Kill(child.PID, unix.SIGKILL) // the leader this shim started
		}
		_ = cmd.Process.Kill()
		select {
		case <-exited:
		case <-time.After(bound):
			t.Error("the shim did not end")
		}
	})

	c := dialShim(t, filepath.Join(dir, shim.SockFile), exited, logPath)
	defer c.Close()
	send := func(typ proto.Type, v any) {
		_ = c.SetWriteDeadline(time.Now().Add(bound))
		if _, err := c.Write(proto.JSON(typ, v)); err != nil {
			t.Fatal(err)
		}
	}
	read := func() (proto.Type, []byte, error) {
		_ = c.SetReadDeadline(time.Now().Add(bound))
		return proto.Read(c)
	}

	send(proto.Hello, proto.HelloMsg{Proto: core.Proto})
	for ready := false; !ready; {
		typ, payload, err := read()
		if err != nil || typ != proto.Status {
			t.Fatalf("want a status, got %#x %s (%v)", byte(typ), payload, err)
		}
		var st proto.StatusMsg
		if err := json.Unmarshal(payload, &st); err != nil {
			t.Fatal(err)
		}
		if st.ID != spec.ID || st.Phase != "running" {
			t.Fatalf("status %+v, want run %s running", st, spec.ID)
		}
		ready = st.Log.Off > int64(len(spec.Banner))
	}

	send(proto.Signal, proto.SignalMsg{N: 1, Sig: proto.SigTerm})
	for acked := false; ; {
		typ, payload, err := read()
		if err != nil {
			if errors.Is(err, os.ErrDeadlineExceeded) || !acked {
				t.Fatalf("read: %v, acked %v", err, acked)
			}
			break // the run's end
		}
		if typ == proto.Ack {
			var ack proto.AckMsg
			if err := json.Unmarshal(payload, &ack); err != nil || ack.N != 1 || ack.Result != proto.Delivered {
				t.Fatalf("ack %s, want 1 delivered", payload)
			}
			acked = true
		}
	}

	select {
	case <-exited:
	case <-time.After(bound):
		t.Fatal("the shim did not end")
	}
	if code := cmd.ProcessState.ExitCode(); code != 0 {
		t.Fatalf("shim exit %d, want 0", code)
	}
	var end shim.End
	data, err = os.ReadFile(filepath.Join(dir, shim.EndFile))
	if err == nil {
		err = json.Unmarshal(data, &end)
	}
	if err != nil || end.Signal != "SIGTERM" || !end.Stopped {
		t.Fatalf("end.json %s (%v), want SIGTERM and stopped", data, err)
	}
}

// dialShim connects to the shim's socket once it listens. A shim that a
// systemd service holds refuses plain launches, which skips the test.
func dialShim(t *testing.T, sock string, exited <-chan struct{}, logPath string) net.Conn {
	t.Helper()
	deadline := time.Now().Add(bound)
	for {
		c, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: sock, Net: "unix"})
		if err == nil {
			return c
		}
		select {
		case <-exited:
			log, _ := os.ReadFile(logPath)
			if strings.Contains(string(log), "inside a systemd service") {
				t.Skip("plain launches are refused here:", string(log))
			}
			t.Fatalf("the shim ended before it listened: %s", log)
		case <-time.After(10 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatal("the shim did not listen:", err)
		}
	}
}
