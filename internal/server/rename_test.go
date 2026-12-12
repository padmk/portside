package server

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/padmk/portside/internal/api"
	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/supervisor"
)

// Renaming a server in the edit form stops it under its old name and, when
// it was wanted running, starts the new name once the old process group
// is gone (the reply comes as the config applies, before that); a stopped
// server stays stopped under its new name.
func TestRenameStartsTheNewNameWhenTheOldWasWanted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	text := "port = 7999\n\n[servers.web]\ncmd = \"sleep 30\"\nport = 0\n\n[servers.idle]\ncmd = \"sleep 30\"\nport = 0\n"
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	_, sup, call := newAPIServer(t, cfg, func(o *Options) { o.ConfigPath = path })
	if err := sup.Start("web", supervisor.StartOptions{}); err != nil {
		t.Fatal(err)
	}
	old := viewNamed(t, sup, "web").PID
	if old == 0 {
		t.Fatal("web did not start")
	}

	if code, body := call(http.MethodPut, "/api/servers/web", `{"name":"site","cmd":"sleep 30","port":0}`); code != http.StatusOK {
		t.Fatalf("rename web: %d %s", code, body)
	}
	if v := viewNamed(t, sup, "site"); !v.Wanted {
		t.Fatalf("site is not wanted after the rename: %+v", v)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		webLive := false
		for _, v := range sup.Snapshot(7999) {
			if v.Name == "web" && v.PID != 0 {
				webLive = true
			}
		}
		site := viewNamed(t, sup, "site")
		if webLive && site.PID != 0 {
			t.Fatalf("site started while web still runs: %+v", site)
		}
		if !webLive && site.PID != 0 && site.PID != old {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("site after the rename: %+v", site)
		}
	}

	if code, body := call(http.MethodPut, "/api/servers/idle", `{"name":"quiet","cmd":"sleep 30","port":0}`); code != http.StatusOK {
		t.Fatalf("rename idle: %d %s", code, body)
	}
	time.Sleep(200 * time.Millisecond)
	if v := viewNamed(t, sup, "quiet"); v.Wanted || v.PID != 0 || v.Status != api.Stopped {
		t.Fatalf("quiet after the rename of a stopped server: %+v", v)
	}
}

// A Stop of the new name that comes while the rename request is still
// under way (the old server takes a second to stop) wins over the start the
// rename asks for.
func TestStopDuringARenameWins(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	text := "port = 7999\n\n[servers.web]\ncmd = \"trap 'sleep 1; exit 0' INT; while :; do sleep 0.1; done\"\nport = 0\n"
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	_, sup, call := newAPIServer(t, cfg, func(o *Options) { o.ConfigPath = path })
	if err := sup.Start("web", supervisor.StartOptions{}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond) // the trap is set
	done := make(chan int, 1)
	go func() {
		code, _ := call(http.MethodPut, "/api/servers/web", `{"name":"site","cmd":"sleep 30","port":0}`)
		done <- code
	}()
	stopped := false
	for deadline := time.Now().Add(10 * time.Second); !stopped && time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if code, _ := call(http.MethodPost, "/api/servers/site/stop", ""); code == http.StatusOK {
			stopped = true
		}
	}
	if !stopped {
		t.Fatal("the new name never appeared")
	}
	if code := <-done; code != http.StatusOK {
		t.Fatalf("rename: %d", code)
	}
	time.Sleep(200 * time.Millisecond)
	if v := viewNamed(t, sup, "site"); v.Wanted || v.PID != 0 {
		t.Fatalf("site after a Stop during its rename: %+v", v)
	}
}

// A disabled server started by hand keeps running under its new name: the
// rename starts it again as it was wanted, and it stays disabled.
func TestRenameKeepsTheManualStartOfADisabledServer(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	text := "port = 7999\nlogin_env = false\n\n[servers.web]\ncmd = \"sleep 30\"\nport = 0\nenabled = false\n"
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	_, sup, call := newAPIServer(t, cfg, func(o *Options) { o.ConfigPath = path })
	if err := sup.Start("web", supervisor.StartOptions{}); err != nil {
		t.Fatal(err)
	}
	if v := viewNamed(t, sup, "web"); v.PID == 0 || !v.Wanted || v.Enabled {
		t.Fatalf("web did not start by hand while disabled: %+v", v)
	}
	if code, body := call(http.MethodPut, "/api/servers/web", `{"name":"site","cmd":"sleep 30","port":0,"enabled":false}`); code != http.StatusOK {
		t.Fatalf("rename web: %d %s", code, body)
	}
	if v := viewNamed(t, sup, "site"); !v.Wanted || v.Enabled {
		t.Fatalf("site after the rename of a disabled server started by hand: %+v", v)
	}
	for deadline := time.Now().Add(10 * time.Second); viewNamed(t, sup, "site").PID == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("site did not start after the rename: %+v", viewNamed(t, sup, "site"))
		}
	}
}
