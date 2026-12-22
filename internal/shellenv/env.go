package shellenv

import (
	"context"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/padmk/portside/internal/config"
)

func lookPath(name, pathEnv string) string {
	if p := FindInPath(name, pathEnv); p != "" {
		return p
	}
	return "/bin/sh"
}

// FindInPath resolves name on pathEnv, then on the current process PATH.
func FindInPath(name, pathEnv string) string {
	if filepath.IsAbs(name) {
		return name
	}
	for _, dir := range filepath.SplitList(pathEnv) {
		cand := filepath.Join(dir, name)
		if st, err := os.Stat(cand); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return cand
		}
	}
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	return ""
}

// PathFor is the PATH servers get from base, the environment with the
// configured path entries, and global, the config's env, which can replace it.
func PathFor(base []string, global map[string]string) string {
	if path, ok := global["PATH"]; ok {
		return path
	}
	return Lookup(base, "PATH")
}

// ServerPath is the PATH servers get with cfg, for a process without a
// daemon (the CLI).
func ServerPath(cfg *config.Config) string {
	env := DaemonEnviron()
	if !cfg.OwnEnv {
		if env = LoginShellEnv(); env == nil {
			env = FallbackEnviron()
		}
	}
	return PathFor(WithPath(env, cfg.PathPrepend), cfg.Env)
}

// GitEnviron is this process's environment for a git command about another
// directory: without the repository variables that a git hook sets, which
// would redirect it.
func GitEnviron() []string {
	return slices.DeleteFunc(os.Environ(), func(kv string) bool {
		k, _, _ := strings.Cut(kv, "=")
		return k == "GIT_DIR" || k == "GIT_WORK_TREE" || k == "GIT_COMMON_DIR"
	})
}

// WithPath puts the configured path entries in front of base's PATH.
func WithPath(base, prepend []string) []string {
	if len(prepend) == 0 {
		return base
	}
	path := strings.Join(prepend, string(os.PathListSeparator)) + string(os.PathListSeparator) + Lookup(base, "PATH")
	return Merge(base, map[string]string{"PATH": path})
}

// keptKeys are the variables a tool environment must not override: PORT and
// the config's env except PATH, sorted. The tool builds its PATH on top of
// the configured one, so setting that again would drop the tool's entries.
func keptKeys(sv config.Server, global map[string]string) []string {
	set := map[string]bool{}
	if sv.Port > 0 {
		set["PORT"] = true
	}
	for k := range global {
		set[k] = true
	}
	for k := range sv.Env {
		set[k] = true
	}
	delete(set, "PATH")
	return slices.Sorted(maps.Keys(set))
}

func launchEnv(base []string, sv config.Server, prepend []string, global map[string]string) []string {
	over := map[string]string{
		"FORCE_COLOR": "1",
		"TERM":        "xterm-256color",
		"COLORTERM":   "truecolor",
	}
	if sv.Port > 0 {
		over["PORT"] = strconv.Itoa(sv.Port)
	}
	if len(prepend) > 0 {
		over["PATH"] = strings.Join(prepend, string(os.PathListSeparator)) + string(os.PathListSeparator) + Lookup(base, "PATH")
	}
	expand := func(v string) string { return strings.ReplaceAll(v, "{PORT}", strconv.Itoa(sv.Port)) }
	for k, v := range global {
		over[k] = expand(v)
	}
	for k, v := range sv.Env {
		over[k] = expand(v)
	}
	if config.IsComposeCommand(sv.Cmd) {
		over["COMPOSE_MENU"] = "false"
	}
	return Merge(base, over)
}

// umaskScript sets the server's umask (checked at load to be octal digits)
// in its shell, before anything else runs; "" keeps the daemon's.
func umaskScript(umask string) string {
	if umask == "" {
		return ""
	}
	return "umask " + umask + "\n"
}

// Launch describes the shell command and environment passed to a new run.
type Launch struct {
	Command string
	Argv    []string
	Env     []string
	Tool    string
	Note    string
	Detect  string
}

// BuildLaunch prepares a server's command and environment for its project tools.
func BuildLaunch(ctx context.Context, base []string, sv config.Server, cfg *config.Config) Launch {
	env := launchEnv(base, sv, cfg.PathPrepend, cfg.Env)
	shellPath := lookPath(cfg.Shell, Lookup(env, "PATH"))
	script := strings.ReplaceAll(sv.Cmd, "{PORT}", strconv.Itoa(sv.Port))
	tool, choice := projectTools(ctx, sv, env, shellPath, keptKeys(sv, cfg.Env))
	return Launch{
		Command: script,
		Argv:    append(slices.Clone(tool.prefix), shellPath, "-c", umaskScript(sv.Umask)+tool.script+script),
		Env:     Merge(env, tool.env),
		Tool:    tool.name,
		Note:    tool.note,
		Detect:  choice.key(),
	}
}

// ToolKey identifies the project tool available to a server from files and PATH.
func ToolKey(base []string, sv config.Server, cfg *config.Config) string {
	env := launchEnv(base, sv, cfg.PathPrepend, cfg.Env)
	return detectTool(sv, Lookup(env, "PATH"), nvmScript(env)).key()
}
