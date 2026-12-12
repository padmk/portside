package agentskill

import (
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/padmk/portside/internal/supervisor"
)

// Dirs are the configuration directories of the coding agents.
type Dirs struct {
	Home   string
	Claude string // CLAUDE_CONFIG_DIR, else ~/.claude
	Codex  string // CODEX_HOME, else ~/.codex
}

// Locate resolves the agents' directories from their environment
// variables (see Getenv); a variable that is unset or not an absolute path
// leaves the default.
func Locate() (Dirs, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Dirs{}, err
	}
	dir := func(key, def string) string {
		v := Getenv(key)
		if rest, ok := strings.CutPrefix(v, "~/"); ok {
			v = filepath.Join(home, rest)
		}
		if !filepath.IsAbs(v) {
			return def
		}
		return filepath.Clean(v)
	}
	return Dirs{
		Home:   home,
		Claude: dir(DirEnv["claude"], filepath.Join(home, ".claude")),
		Codex:  dir(DirEnv["codex"], filepath.Join(home, ".codex")),
	}, nil
}

// DirEnv names, by agent, the variable that moves its directory from the
// default, ~/.<agent>.
var DirEnv = map[string]string{"claude": "CLAUDE_CONFIG_DIR", "codex": "CODEX_HOME"}

// Of returns the directory of agent ("claude" or "codex").
func (d Dirs) Of(agent string) string {
	if agent == "claude" {
		return d.Claude
	}
	return d.Codex
}

// Moved reports whether agent's directory is not its default.
func (d Dirs) Moved(agent string) bool {
	return d.Of(agent) != filepath.Join(d.Home, "."+agent)
}

// Getenv returns key from this process's environment. A process started
// outside a terminal (the daemon under launchd or systemd, the app's
// helper) lacks the variables set in shell startup files, so there it
// falls back to the login shell's environment, read once.
func Getenv(key string) string {
	if v, ok := os.LookupEnv(key); ok || os.Getenv("TERM") != "" {
		return v
	}
	for _, kv := range ShellEnv() {
		if v, ok := strings.CutPrefix(kv, key+"="); ok {
			return v
		}
	}
	return ""
}

// ShellEnv is the login shell's environment, read once (nil when it could
// not be read).
func ShellEnv() []string {
	shell.once.Do(func() { shell.env = supervisor.LoginShellEnv() })
	return shell.env
}

var shell struct {
	once sync.Once
	env  []string
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
