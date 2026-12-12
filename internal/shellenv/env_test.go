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
