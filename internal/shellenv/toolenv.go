package shellenv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/padmk/portside/internal/app"
	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/paths"
)

// Servers start in their directory from an environment read once in the home
// directory, so per-project tool versions that a terminal would pick up on
// `cd` (direnv, devbox, mise, fnm or nvm) are applied by running the command
// through that tool.

// toolLaunch is how a server's shell is started inside its tool environment.
type toolLaunch struct {
	name   string            // tool shown in the view and log, "" for none
	prefix []string          // argv before the shell; the first is an absolute path
	script string            // shell code run before the command
	env    map[string]string // extra variables for the started process only
	note   string            // a warning for the server log
}

// used reports whether the command runs inside a tool environment.
func (t toolLaunch) used() bool { return len(t.prefix) > 0 || t.script != "" }

// toolChoice is the tool that detection picks from files and PATH alone,
// without running anything. Its key is compared for stale checks, so that,
// for example, a new .envrc marks a running server stale.
type toolChoice struct {
	name string // direnv, devbox, mise, fnm or nvm; "" for none
	bin  string // the tool's executable, or nvm.sh for nvm
	file string // the file that selected it
}

func (c toolChoice) key() string {
	if c.name == "" {
		return ""
	}
	return c.name + ":" + c.file
}

// detectTool picks, for automatic wrapping, the first tool in a fixed order
// that has a file in the server directory or a parent up to the repository
// root and an executable on pathEnv. Container commands are never wrapped,
// and Node version files only apply to a Node command or a server directory
// with a package.json.
func detectTool(sv config.Server, pathEnv, nvm string) toolChoice {
	if (sv.Wrap != "" && sv.Wrap != config.WrapAuto) || containerCommand(sv.Cmd) {
		return toolChoice{}
	}
	dirs := projectDirs(sv.Dir)
	if f := findUp(dirs, ".envrc"); f != "" {
		if bin := ExecutableIn("direnv", pathEnv); bin != "" {
			return toolChoice{"direnv", bin, f}
		}
	}
	if f := findUp(dirs, "devbox.json"); f != "" {
		if bin := ExecutableIn("devbox", pathEnv); bin != "" {
			return toolChoice{"devbox", bin, f}
		}
	}
	if f := findUp(dirs, "mise.toml", ".mise.toml", ".config/mise.toml", "mise/config.toml", ".tool-versions"); f != "" {
		if bin := ExecutableIn("mise", pathEnv); bin != "" {
			return toolChoice{"mise", bin, f}
		}
	}
	if !nodeCommand(sv.Cmd) && findUp(dirs[:1], "package.json") == "" {
		return toolChoice{}
	}
	if f := findUp(dirs, ".nvmrc", ".node-version"); f != "" {
		if bin := ExecutableIn("fnm", pathEnv); bin != "" {
			return toolChoice{"fnm", bin, f}
		}
		if nvm != "" && filepath.Base(f) == ".nvmrc" {
			return toolChoice{"nvm", nvm, f}
		}
	}
	return toolChoice{}
}

// projectTools decides how sv's shell starts: through its configured wrap,
// else through the detected tool when that works without installing
// anything. keep names the variables (PORT and the config's env but PATH) that the
// shell sets again once the tool has loaded the project's environment, so
// that an .envrc or a mise [env] cannot override them. Their values travel
// in the environment, never in argv.
func projectTools(ctx context.Context, sv config.Server, env []string, shellPath string, keep []string) (toolLaunch, toolChoice) {
	t, c := chooseTool(ctx, sv, env, shellPath)
	if !t.used() {
		return t, c
	}
	if script := keepScript(shellPath, keep); script != "" {
		t.script += script
		if t.env == nil {
			t.env = map[string]string{}
		}
		for _, k := range keep {
			if validName(k) {
				t.env[keepVar(k)] = Lookup(env, k)
			}
		}
	}
	return t, c
}

func chooseTool(ctx context.Context, sv config.Server, env []string, shellPath string) (toolLaunch, toolChoice) {
	pathEnv := Lookup(env, "PATH")
	switch sv.Wrap {
	case config.WrapNone:
		return toolLaunch{}, toolChoice{}
	case "", config.WrapAuto:
	default:
		words, err := wrapWords(sv.Wrap)
		if err != nil {
			return toolLaunch{note: "wrap: " + err.Error() + "; running the command without it"}, toolChoice{}
		}
		bin := ExecutableIn(words[0], pathEnv)
		if bin == "" {
			return toolLaunch{note: "wrap: command not found on PATH; running the command without it"}, toolChoice{}
		}
		return toolLaunch{name: "custom", prefix: append([]string{bin}, words[1:]...)}, toolChoice{}
	}
	c := detectTool(sv, pathEnv, nvmScript(env))
	shell := filepath.Base(shellPath)
	posix := posixShells[shell] && shell != "fish"
	file := paths.ShortenHome(c.file)
	switch c.name {
	case "direnv":
		if !direnvAllowed(ctx, c.bin, sv.Dir, env) {
			return toolLaunch{note: "direnv: .envrc is not allowed; run `direnv allow` in " + sv.Dir + " to use it"}, c
		}
		return toolLaunch{name: "direnv", prefix: []string{c.bin, "exec", sv.Dir}}, c
	case "devbox":
		// Loaded into the server's shell, so the command text and the
		// working directory stay as they are.
		if !posix {
			return toolLaunch{note: "devbox: " + shell + " cannot load `devbox shellenv`; running the command without devbox"}, c
		}
		// The output is captured first so that a failed shellenv reaches
		// the note (eval of empty text succeeds); --init-hook runs the
		// project's init_hook as `devbox shell` does.
		failed := shellQuote("devbox: `devbox shellenv` failed; running the command without it")
		script := "__tool_env=$(" + shellQuote(c.bin) + " shellenv --init-hook --config " + shellQuote(filepath.Dir(c.file)) + ") && eval \"$__tool_env\" || echo " + failed + " >&2; unset __tool_env\n"
		return toolLaunch{name: "devbox", script: script}, c
	case "mise":
		// A start never installs tools; mise reports missing ones and runs
		// the command with what is installed.
		return toolLaunch{name: "mise", prefix: []string{c.bin, "exec", "--cd", sv.Dir, "--"}, env: map[string]string{"MISE_EXEC_AUTO_INSTALL": "false"}}, c
	case "fnm":
		using := "--using=" + c.file
		if !commandSucceeds(ctx, env, sv.Dir, c.bin, "exec", using, "--", "true") {
			return toolLaunch{note: "fnm: the Node version in " + file + " is not installed (`fnm install` there installs it); running the command without fnm"}, c
		}
		return toolLaunch{name: "fnm", prefix: []string{c.bin, "exec", using, "--"}}, c
	case "nvm":
		// nvm is a shell function; load it into the server's shell.
		if !posix {
			return toolLaunch{}, c
		}
		missing := shellQuote("nvm: the Node version in " + file + " is not installed (`nvm install` there installs it); running with the default node")
		return toolLaunch{name: "nvm", script: ". " + shellQuote(c.bin) + " --no-use && { nvm use || echo " + missing + " >&2; }\n"}, c
	}
	return toolLaunch{}, c
}

// containerCommand reports whether cmd runs containers, which bring their
// own tools.
func containerCommand(cmd string) bool {
	if config.IsComposeCommand(cmd) {
		return true
	}
	for _, w := range commandWords(cmd) {
		switch w {
		case "docker", "podman", "docker-compose", "podman-compose", "nerdctl":
			return true
		}
	}
	return false
}

// nodeTools are commands that run on Node and so follow .nvmrc.
var nodeTools = map[string]bool{
	"node": true, "npm": true, "npx": true, "pnpm": true, "pnpx": true, "yarn": true, "corepack": true,
	"vite": true, "next": true, "nuxt": true, "nuxi": true, "astro": true, "remix": true, "tsx": true,
	"ts-node": true, "nodemon": true, "ng": true, "webpack": true, "turbo": true, "nx": true,
	"vitepress": true, "storybook": true, "expo": true,
}

func nodeCommand(cmd string) bool {
	for _, w := range commandWords(cmd) {
		if nodeTools[w] {
			return true
		}
	}
	return false
}

// wrapWords splits a custom wrap into words as a POSIX shell does, without
// expanding anything: spaces separate words, single quotes keep their text,
// double quotes keep theirs but for backslashes before \, ", $ and `, and a
// backslash outside quotes keeps the next character.
func wrapWords(s string) ([]string, error) {
	var words []string
	var word strings.Builder
	inWord := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case ' ', '\t', '\n':
			if inWord {
				words = append(words, word.String())
				word.Reset()
				inWord = false
			}
			continue
		case '\'':
			end := strings.IndexByte(s[i+1:], '\'')
			if end < 0 {
				return nil, errors.New("unclosed quote")
			}
			word.WriteString(s[i+1 : i+1+end])
			i += end + 1
		case '"':
			closed := false
			for i++; i < len(s); i++ {
				if s[i] == '"' {
					closed = true
					break
				}
				if s[i] == '\\' && i+1 < len(s) && strings.IndexByte("\\\"$`", s[i+1]) >= 0 {
					i++
				}
				word.WriteByte(s[i])
			}
			if !closed {
				return nil, errors.New("unclosed quote")
			}
		case '\\':
			if i+1 == len(s) {
				return nil, errors.New("trailing backslash")
			}
			i++
			word.WriteByte(s[i])
		default:
			word.WriteByte(c)
		}
		inWord = true
	}
	if inWord {
		words = append(words, word.String())
	}
	if len(words) == 0 {
		return nil, errors.New("no command")
	}
	return words, nil
}

// commandWords splits a shell command, roughly, into the base names of its
// words: enough to recognize the programs it runs.
func commandWords(cmd string) []string {
	fields := strings.FieldsFunc(cmd, func(r rune) bool {
		return strings.ContainsRune(" \t\r\n;&|()`\"'", r)
	})
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		out = append(out, filepath.Base(f))
	}
	return out
}

// keepVar carries k's value past the tool into the server's shell.
func keepVar(k string) string { return "__" + app.Env("KEEP_"+k) }

// keepScript sets keep again from their carriers and removes the carriers,
// in the syntax of the server's shell; "" for a shell it cannot write.
func keepScript(shellPath string, keep []string) string {
	shell := filepath.Base(shellPath)
	if !posixShells[shell] {
		return ""
	}
	var b strings.Builder
	for _, k := range keep {
		if !validName(k) {
			continue
		}
		v := keepVar(k)
		// A carrier that a custom wrap dropped leaves k as the tool set it.
		if shell == "fish" {
			fmt.Fprintf(&b, "if set -q %s; set -gx %s $%s; set -e %s; end\n", v, k, v, v)
		} else {
			fmt.Fprintf(&b, "if [ -n \"${%s+x}\" ]; then export %s=\"$%s\"; unset %s; fi\n", v, k, v, v)
		}
	}
	return b.String()
}

// validName reports whether k can be named in shell code as a variable.
func validName(k string) bool {
	if k == "" || (k[0] >= '0' && k[0] <= '9') {
		return false
	}
	for _, r := range k {
		if r != '_' && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') {
			return false
		}
	}
	return true
}

func commandSucceeds(ctx context.Context, env []string, dir, bin string, args ...string) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.WaitDelay = time.Second
	cmd.Dir = dir
	cmd.Env = env
	return cmd.Run() == nil
}

// projectDirs lists dir and its parents up to the repository root (the
// first one holding .git), or only dir outside a repository.
func projectDirs(dir string) []string {
	var out []string
	for d := filepath.Clean(dir); ; {
		out = append(out, d)
		if _, err := os.Lstat(filepath.Join(d, ".git")); err == nil {
			return out
		}
		parent := filepath.Dir(d)
		if parent == d {
			return out[:1]
		}
		d = parent
	}
}

// findUp returns the first of names found in dirs, nearest directory first.
func findUp(dirs []string, names ...string) string {
	for _, d := range dirs {
		for _, n := range names {
			p := filepath.Join(d, n)
			if st, err := os.Stat(p); err == nil && !st.IsDir() {
				return p
			}
		}
	}
	return ""
}

// ExecutableIn finds name on pathEnv only, unlike FindInPath, so tools the
// server's environment does not have are not used.
func ExecutableIn(name, pathEnv string) string {
	if filepath.IsAbs(name) {
		if st, err := os.Stat(name); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return name
		}
		return ""
	}
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			continue
		}
		cand := filepath.Join(dir, name)
		if st, err := os.Stat(cand); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return cand
		}
	}
	return ""
}

// direnvAllowed reports whether direnv would load the .envrc for dir.
// `direnv exec` fails on a blocked file, while a terminal still runs the
// command; an unknown answer (an older direnv) counts as allowed.
func direnvAllowed(ctx context.Context, bin, dir string, env []string) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "status", "--json")
	cmd.WaitDelay = time.Second
	cmd.Dir = dir
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		return true
	}
	var st struct {
		State struct {
			FoundRC *struct {
				Allowed int `json:"allowed"`
			} `json:"foundRC"`
		} `json:"state"`
	}
	if json.Unmarshal(out, &st) != nil || st.State.FoundRC == nil {
		return true
	}
	return st.State.FoundRC.Allowed == 0
}

// nvmScript is nvm.sh of env's nvm installation, "" without one.
func nvmScript(env []string) string {
	dir := Lookup(env, "NVM_DIR")
	if dir == "" {
		home := Lookup(env, "HOME")
		if home == "" {
			return ""
		}
		dir = filepath.Join(home, ".nvm")
	}
	p := filepath.Join(dir, "nvm.sh")
	if _, err := os.Stat(p); err != nil {
		return ""
	}
	return p
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
