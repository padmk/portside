package shellenv

import (
	"github.com/padmk/portside/internal/config"
	"testing"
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
