package shellenv

import (
	"os"
	"testing"

	"github.com/padmk/portside/internal/app"
	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/paths"
)

func TestLaunchEnvDisablesComposeMenu(t *testing.T) {
	base := []string{"PATH=/bin", "COMPOSE_MENU=true"}
	for _, cmd := range []string{"docker compose up", "docker-compose up", "podman compose up"} {
		env := launchEnv(base, config.Server{Cmd: cmd, Port: 3010, Env: map[string]string{"COMPOSE_MENU": "true"}}, nil, nil)
		if got := Lookup(env, "COMPOSE_MENU"); got != "false" {
			t.Errorf("%s: COMPOSE_MENU=%s", cmd, got)
		}
		if got := Lookup(env, "PORT"); got != "3010" {
			t.Errorf("PORT=%s", got)
		}
	}
	env := launchEnv(base, config.Server{Cmd: "pnpm dev"}, nil, nil)
	if got := Lookup(env, "COMPOSE_MENU"); got != "true" {
		t.Errorf("non-compose COMPOSE_MENU=%s", got)
	}
}

func TestDaemonEnvironDropsServiceStartVariables(t *testing.T) {
	t.Setenv("INVOCATION_ID", "abc")
	t.Setenv("LISTEN_FDS", "1")
	t.Setenv("XPC_SERVICE_NAME", "application.test.1.1")
	t.Setenv("LISTEN_ADDR", "127.0.0.1")
	for _, k := range []string{"_", "PWD", "OLDPWD", "SHLVL"} {
		t.Setenv(k, "/bin/"+k)
	}
	env := DaemonEnviron()
	for _, k := range []string{"INVOCATION_ID", "LISTEN_FDS", "XPC_SERVICE_NAME", "_", "PWD", "OLDPWD", "SHLVL"} {
		if v := Lookup(env, k); v != "" {
			t.Errorf("%s=%s kept", k, v)
		}
	}
	if Lookup(env, "LISTEN_ADDR") != "127.0.0.1" || Lookup(env, "PATH") == "" {
		t.Error("a user variable was dropped")
	}
	if env, _ := (&Cache{}).Cached(true); Lookup(env, "INVOCATION_ID") != "" {
		t.Error("the daemon's own environment keeps INVOCATION_ID")
	}
}

// A service definition pins the config and state paths. At their defaults
// they say nothing new, so servers get the same environment from a daemon
// the service started and from one started without them, and do not look
// changed after a move between the two. Other paths reach servers.
func TestDefaultLocationsAreNoChangeForServers(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_STATE_HOME", "")
	config, state := app.Env("CONFIG"), app.Env("STATE_DIR")
	for _, k := range []string{config, state} {
		t.Setenv(k, "") // restores what the test process has
		if err := os.Unsetenv(k); err != nil {
			t.Fatal(err)
		}
	}
	own, login := DaemonEnviron(), loginEnviron("/bin/sh")

	t.Setenv(config, paths.DefaultConfigFile())
	t.Setenv(state, paths.StateDir())
	if got := DaemonEnviron(); !Same(own, got, nil) {
		t.Errorf("pinned default paths change the daemon's environment: %q, without them %q", got, own)
	}
	if got := loginEnviron("/bin/sh"); !Same(login, got, nil) {
		t.Errorf("pinned default paths change the login environment: %q, without them %q", got, login)
	}

	t.Setenv(config, "/elsewhere/config.toml")
	t.Setenv(state, "/elsewhere/state")
	if got := loginEnviron("/bin/sh"); Lookup(got, config) != "/elsewhere/config.toml" || Lookup(got, state) != "/elsewhere/state" {
		t.Error("an isolated daemon's paths do not reach its servers")
	}
}
