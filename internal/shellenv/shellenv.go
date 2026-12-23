package shellenv

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/padmk/portside/internal/app"
	"github.com/padmk/portside/internal/paths"
)

// The daemon may be started by launchd or systemd with a bare environment, so
// servers would not find node, pnpm or uv. Like editors do, it asks the user's
// login shell for its environment once in a while and runs servers with that.

const shellEnvTTL = 10 * time.Minute

// Cache caches the login shell's environment. The configuration chooses
// whether to use it. Reads and diagnostic writes run outside the cache lock.
type Cache struct {
	mu  sync.Mutex
	env []string
	// volatile holds the keys whose values differed between two reads in a
	// row; they never mark servers stale.
	volatile map[string]bool
	probed   bool
	probing  bool
	fetched  time.Time
	read     ShellRead
	// reading is closed when the shared read finishes.
	reading chan struct{}
	// readShell reads the login shell; nil is ReadLoginShell.
	readShell func() (ShellRead, []string)
}

// SetReader sets the function used for subsequent cache refreshes.
func (s *Cache) SetReader(read func() (ShellRead, []string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.readShell = read
}

// Store replaces the cached login environment. A nil environment makes
// the next Get refresh the cache.
func (s *Cache) Store(env []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.env, s.fetched = env, time.Now()
}

const envMarker = "__ENV_BEGIN__"

// Cached returns the selected environment and its volatile keys. For login
// environments it returns nil while the volatile keys are being found.
func (s *Cache) Cached(own bool) ([]string, map[string]bool) {
	if own {
		return DaemonEnviron(), nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.probing {
		return nil, nil
	}
	return s.env, s.volatile
}

// Get returns the environment for a configuration snapshot. A cancelled
// caller or an invalidated snapshot can stop waiting for the shared read.
func (s *Cache) Get(ctx context.Context, own bool, changed <-chan struct{}) []string {
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-changed:
			return nil
		default:
		}
		if own {
			return DaemonEnviron()
		}
		s.mu.Lock()
		if s.env != nil && time.Since(s.fetched) < shellEnvTTL {
			env := s.env
			s.mu.Unlock()
			return env
		}
		done := s.reading
		if done == nil {
			done = make(chan struct{})
			s.reading = done
			go s.refresh(ctx, changed, done, s.readShell)
		}
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil
		case <-changed:
			return nil
		case <-done:
		}
	}
}

// refresh owns one read. Before starting it, check that the caller still
// needs it. Once started, it can fill the cache for other callers too.
func (s *Cache) refresh(ctx context.Context, changed <-chan struct{}, done chan struct{}, readShell func() (ShellRead, []string)) {
	var describe string
	defer func() {
		s.mu.Lock()
		s.reading = nil
		close(done)
		s.mu.Unlock()
		if describe != "" {
			log.Print(describe)
		}
	}()
	if readShell == nil {
		readShell = ReadLoginShell
	}
	select {
	case <-ctx.Done():
		return
	case <-changed:
		return
	default:
	}
	read, env := readShell()
	s.mu.Lock()
	cold := s.env == nil
	s.mu.Unlock()
	var fallback []string
	if env == nil && cold {
		fallback = FallbackEnviron() //nolint:contextcheck // the read is shared, so it outlives the caller that asked first
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if env != nil && !s.probed && !s.probing {
		// A second read finds session-specific values without delaying starts.
		s.probing = true
		go func() {
			_, again := readShell()
			var volatile map[string]bool
			if again != nil {
				volatile = differingKeys(env, again)
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			s.probing = false
			if again != nil {
				s.volatile, s.probed = volatile, true
			}
		}()
	}
	if read.Shell != s.read.Shell || read.Used != s.read.Used || read.Err != s.read.Err {
		describe = read.Describe()
	}
	s.read = read
	if env != nil {
		s.env = env
	} else if s.env == nil && fallback != nil {
		s.env = fallback
	}
	s.fetched = time.Now()
}

// LoginShellEnv reads the account's login-shell environment once, for
// commands outside the daemon (such as the app's helper, which starts with a
// minimal PATH). It returns nil when the shell cannot be read.
func LoginShellEnv() []string {
	_, env := ReadLoginShell()
	return env
}

// ShellRead describes one read of the login-shell environment.
type ShellRead struct {
	Shell string // the account's login shell
	Used  string // the shell that was read: Shell, or bash or zsh in place of a non-POSIX one
	Err   string // why the read failed; servers then keep the last good read, else get FallbackEnviron
	Path  string // PATH from the read
}

// Fallback reports whether another shell was read in place of the login shell.
func (r ShellRead) Fallback() bool { return r.Used != r.Shell }

// Describe is a one-line summary for logs.
func (r ShellRead) Describe() string {
	switch {
	case r.Err != "":
		return fmt.Sprintf("login shell %s: environment not read (%s); servers keep the last environment read, or get only the daemon's PATH and basic variables", r.Used, r.Err)
	case r.Fallback():
		return fmt.Sprintf("login shell %s cannot be read directly; read the environment of %s -l -i instead", r.Shell, r.Used)
	default:
		return "login shell " + r.Shell + ": environment read"
	}
}

// ReadLoginShell reads the environment of the account's login shell. The
// environment is nil when the read fails.
func ReadLoginShell() (ShellRead, []string) {
	sh := accountShell()
	if sh == "" {
		sh = os.Getenv("SHELL")
	}
	if sh == "" {
		if _, err := os.Stat("/bin/zsh"); err == nil {
			sh = "/bin/zsh"
		} else {
			sh = "/bin/sh"
		}
	}
	r := ShellRead{Shell: sh, Used: sh}
	if !posixShells[filepath.Base(sh)] {
		// nushell, tcsh, xonsh and others take other flags and syntax; a
		// login zsh or bash still reads the system and profile settings.
		r.Used = fallbackShell()
		if r.Used == "" {
			r.Used = sh
			r.Err = "not a POSIX shell, and no zsh or bash to read instead"
			return r, nil
		}
	}
	env, err := readShell(r.Used, r.Shell)
	if err != nil {
		r.Err = err.Error()
		return r, nil
	}
	r.Path = Lookup(env, "PATH")
	return r, env
}

// posixShells take -l and -c like sh; fish too, and it runs the same command.
var posixShells = map[string]bool{"sh": true, "bash": true, "zsh": true, "fish": true, "ksh": true, "mksh": true, "dash": true}

func fallbackShell() string {
	for _, sh := range []string{"/bin/zsh", "/bin/bash", "/usr/bin/zsh", "/usr/bin/bash"} {
		if _, err := os.Stat(sh); err == nil {
			return sh
		}
	}
	for _, name := range []string{"zsh", "bash"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	return ""
}

// envProgram is env by absolute path, so that neither a shell function nor a
// missing `command` builtin gets in the way.
func envProgram() string {
	if _, err := os.Stat("/usr/bin/env"); err == nil {
		return "/usr/bin/env"
	}
	return "env"
}

// readShell reads the environment that sh sets up for an account whose login
// shell is account.
func readShell(sh, account string) ([]string, error) {
	agents, agentsKnown := sshAgents()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	args := []string{"-l", "-c", "printf '" + envMarker + "'; " + envProgram() + " -0"}
	// Interactive mode reads rc files (where most users set PATH) but some
	// shells print noise or hang on it, hence the marker and the timeout.
	if base := filepath.Base(sh); base == "zsh" || base == "bash" || base == "fish" {
		args = append([]string{"-i"}, args...)
	}
	cmd := exec.CommandContext(ctx, sh, args...)
	cmd.Stdin = nil
	cmd.WaitDelay = time.Second
	cmd.Env = loginEnviron(account)
	out, err := cmd.Output()
	if err != nil && len(out) == 0 {
		if ctx.Err() != nil {
			return nil, errors.New("timed out")
		}
		return nil, err
	}
	_, after, ok := bytes.Cut(out, []byte(envMarker))
	if !ok {
		return nil, errors.New("no environment in its output")
	}
	var env []string
	for kv := range bytes.SplitSeq(after, []byte{0}) {
		s := string(kv)
		if !strings.Contains(s, "=") {
			continue
		}
		k := s[:strings.IndexByte(s, '=')]
		switch k {
		// Values of the shell that was read, of no use to servers.
		case "SHLVL", "PWD", "OLDPWD", "_", "TERM_PROGRAM", "TERM_SESSION_ID", "TMUX", "TMUX_PANE", "STARSHIP_SESSION_KEY":
			continue
		}
		env = append(env, s)
	}
	if len(env) == 0 {
		return nil, errors.New("empty environment")
	}
	if !agentsKnown {
		return env, nil
	}
	return stopSpawnedAgent(env, agents), nil
}

// CLocale returns the process environment with a stable locale for ps.
func CLocale() []string {
	return append(os.Environ(), "LC_ALL=C", "LC_TIME=C", "LANG=C")
}

const psWait = 5 * time.Second

// sshAgents lists the ssh-agent processes running now, and whether the list
// could be read.
func sshAgents() (map[int]bool, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), psWait)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ps", "-A", "-o", "pid=,comm=")
	cmd.Env = CLocale()
	out, err := cmd.Output()
	if err != nil {
		return nil, false
	}
	agents := map[int]bool{}
	for line := range strings.SplitSeq(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || filepath.Base(strings.Join(f[1:], " ")) != "ssh-agent" {
			continue
		}
		if pid, err := strconv.Atoi(f[0]); err == nil {
			agents[pid] = true
		}
	}
	return agents, true
}

// stopSpawnedAgent ends an ssh-agent that the shell's rc files started for
// this read (`eval $(ssh-agent)`), which would otherwise be left behind on
// every read, and gives servers the daemon's own agent instead. before
// lists the agents running before the read: one the rc files reuse belongs
// to the user's terminals.
func stopSpawnedAgent(env []string, before map[int]bool) []string {
	v := Lookup(env, "SSH_AGENT_PID")
	if v == "" || v == os.Getenv("SSH_AGENT_PID") {
		return env
	}
	pid, err := strconv.Atoi(v)
	if err != nil || pid <= 1 || before[pid] || filepath.Base(processName(pid)) != "ssh-agent" {
		return env
	}
	_ = syscall.Kill(pid, syscall.SIGTERM)
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if !strings.HasPrefix(kv, "SSH_AGENT_PID=") && !strings.HasPrefix(kv, "SSH_AUTH_SOCK=") {
			out = append(out, kv)
		}
	}
	for _, k := range []string{"SSH_AUTH_SOCK", "SSH_AGENT_PID"} {
		if own, ok := os.LookupEnv(k); ok {
			out = append(out, k+"="+own)
		}
	}
	return out
}

func processName(pid int) string {
	ctx, cancel := context.WithTimeout(context.Background(), psWait)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ps", "-o", "comm=", "-p", strconv.Itoa(pid))
	cmd.Env = CLocale()
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// sessionPrefixes name variables that terminals, prompts and version
// managers set for each shell session.
var sessionPrefixes = []string{"FNM_", "ATUIN_", "__MISE_", "KITTY_", "WEZTERM_", "ITERM_", "GHOSTTY_", "VSCODE_", "ZELLIJ", "TERM_SESSION_ID", "SSH_AGENT_PID", "WINDOWID", "SECURITYSESSIONID"}

// sessionValue reports whether a variable describes the shell session that
// was read rather than the user's setup.
func sessionValue(k, v string) bool {
	for _, p := range sessionPrefixes {
		if strings.HasPrefix(k, p) {
			return true
		}
	}
	// The socket of an agent that a shell started, in a temporary directory.
	return k == "SSH_AUTH_SOCK" && strings.Contains(v, "/ssh-") && strings.HasPrefix(filepath.Base(v), "agent.")
}

// serviceStartVars are the variables a service manager sets for one start of
// the daemon or that address the daemon's own job: systemd's per-start and
// notification variables (systemd.exec(5), "Environment Variables in Spawned
// Processes") and launchd's job name, which for a daemon an app started
// names that app's launch, and the variables the shell that started the
// daemon sets for its own process (`_`, `PWD`, `OLDPWD`, `SHLVL`). They
// describe the daemon's start, not the user's setup, so servers never get
// them.
var serviceStartVars = map[string]bool{
	"INVOCATION_ID": true, "JOURNAL_STREAM": true, "SYSTEMD_EXEC_PID": true,
	"MAINPID": true, "MANAGERPID": true, "NOTIFY_SOCKET": true, "PIDFILE": true, "FDSTORE": true,
	"LISTEN_FDS": true, "LISTEN_PID": true, "LISTEN_PIDFDID": true, "LISTEN_FDNAMES": true,
	"WATCHDOG_PID": true, "WATCHDOG_USEC": true,
	"SERVICE_RESULT": true, "EXIT_CODE": true, "EXIT_STATUS": true,
	"MONITOR_SERVICE_RESULT": true, "MONITOR_EXIT_CODE": true, "MONITOR_EXIT_STATUS": true, "MONITOR_INVOCATION_ID": true, "MONITOR_UNIT": true,
	"TRIGGER_UNIT": true, "TRIGGER_PATH": true, "TRIGGER_TIMER_REALTIME_USEC": true, "TRIGGER_TIMER_MONOTONIC_USEC": true,
	"REMOTE_ADDR": true, "REMOTE_PORT": true,
	"MEMORY_PRESSURE_WATCH": true, "MEMORY_PRESSURE_WRITE": true,
	"XPC_SERVICE_NAME": true, "_": true, "PWD": true, "OLDPWD": true, "SHLVL": true,
}

// DaemonEnviron is the daemon's own environment without serviceStartVars:
// what servers, hooks and helper commands get when the config turns the login
// shell off. The default config and state paths, which a service definition
// pins, are left out too: a daemon started another way does not have them,
// and servers would look changed after each move between the two.
func DaemonEnviron() []string {
	return slices.DeleteFunc(withoutServiceStart(os.Environ()), paths.NamesDefault)
}

// startSettings are this product's variables that a daemon reads.
var startSettings = []string{app.Env("CONFIG"), app.Env("STATE_DIR"), app.Env("PORT"), app.Env("DEV_ORIGIN")}

// StartEnviron is what a client hands to a daemon that the service manager
// starts for it: the login variables that a daemon takes from the session
// that started it (loginEnviron), and PATH, its fallback until the login
// shell was read. Nothing else of the client's session reaches the daemon:
// of this product's variables only its settings, since a hook's hold a
// server's log.
func StartEnviron() []string {
	env := slices.DeleteFunc(loginSession(DaemonEnviron()), func(kv string) bool {
		k, _, _ := strings.Cut(kv, "=")
		return strings.HasPrefix(k, app.Env("")) && !slices.Contains(startSettings, k)
	})
	if path := os.Getenv("PATH"); path != "" {
		env = append(env, "PATH="+path)
	}
	return env
}

// loginSession are the entries of env that a login passes on: loginVars, the
// locale and this product's own variables.
func loginSession(env []string) []string {
	var out []string
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if loginVars[k] || (strings.HasPrefix(k, "LC_") && k != "LC_ALL") || strings.HasPrefix(k, app.Env("")) {
			out = append(out, kv)
		}
	}
	return out
}

// loginVars are the variables a login session has before its shell reads any
// file: the account, the locale, the ssh agent, the desktop session's
// endpoints and WSL's. LC_ALL is not among them: no login sets it, and coding
// agents do.
var loginVars = map[string]bool{
	"HOME": true, "USER": true, "LOGNAME": true, "TZ": true, "LANG": true, "LANGUAGE": true,
	"SSH_AUTH_SOCK": true, "__CF_USER_TEXT_ENCODING": true,
	"DISPLAY": true, "WAYLAND_DISPLAY": true, "XAUTHORITY": true, "DBUS_SESSION_BUS_ADDRESS": true,
	"XDG_RUNTIME_DIR": true, "XDG_SESSION_TYPE": true, "XDG_CURRENT_DESKTOP": true, "XDG_SESSION_DESKTOP": true,
	"XDG_DATA_DIRS": true, "XDG_CONFIG_DIRS": true,
	"WSL_DISTRO_NAME": true, "WSL_INTEROP": true, "WSLENV": true,
}

// loginPath is the PATH a login starts with, before the system's and the
// user's shell files add to it.
const loginPath = "/usr/local/bin:/usr/bin:/bin:/usr/local/sbin:/usr/sbin:/sbin"

// systemEnvironment holds the variables Linux gives every login (pam_env).
const systemEnvironment = "/etc/environment"

// loginEnviron is the environment that a login of an account with the shell
// sh starts with, and the one its shell is read with. A daemon
// started from a terminal or a coding agent, or by an app that `open` started
// there, inherits that session: its tokens, NO_COLOR, PAGER or a virtual
// environment on PATH. Those are not the user's setup, so only loginVars pass
// and the system's and the shell's own files add the rest. The environment of
// a daemon that systemd itself started is the user manager's (environment.d,
// the unit's Environment=), so it passes whole.
func loginEnviron(sh string) []string {
	own := DaemonEnviron()
	if startedBySystemd() {
		return own
	}
	env := []string{"PATH=" + loginPath}
	if runtime.GOOS == "linux" {
		env = append(env, readEnvironment(systemEnvironment)...)
	}
	if sh != "" {
		env = append(env, "SHELL="+sh)
	}
	env = append(env, loginSession(own)...)
	if dir := userTempDir(); dir != "" {
		env = append(env, "TMPDIR="+dir)
	}
	if Lookup(own, "WSL_DISTRO_NAME") != "" {
		env = append(env, "PATH="+withWindowsPath(Lookup(env, "PATH"), Lookup(own, "PATH")))
	}
	return Merge(env, nil)
}

// windowsDir is a directory of a Windows drive as WSL mounts it.
var windowsDir = regexp.MustCompile(`^/mnt/[a-z]/`)

// withWindowsPath adds the Windows directories of the daemon's PATH, which
// WSL appends when it starts a login and no shell file knows.
func withWindowsPath(path, own string) string {
	dirs := filepath.SplitList(path)
	for _, dir := range filepath.SplitList(own) {
		if windowsDir.MatchString(dir) && !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	return strings.Join(dirs, string(os.PathListSeparator))
}

// FallbackEnviron is what servers get when the login shell cannot be read:
// the login environment with the daemon's own PATH, so that commands are
// still found and nothing else of the session that started it gets through.
func FallbackEnviron() []string {
	env := loginEnviron(accountShell())
	if path := os.Getenv("PATH"); path != "" {
		env = Merge(env, map[string]string{"PATH": path})
	}
	return env
}

// startedBySystemd reports whether this process is the main process of a
// unit: systemd names it (248 and later), or it runs in the cgroup of this
// product's service. INVOCATION_ID does not tell, as every terminal that a
// desktop starts through systemd passes it on.
func startedBySystemd() bool {
	if os.Getenv("SYSTEMD_EXEC_PID") == strconv.Itoa(os.Getpid()) {
		return true
	}
	groups, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return false
	}
	for line := range strings.Lines(string(groups)) {
		if strings.HasSuffix(strings.TrimSpace(line), "/"+app.ID+".service") {
			return true
		}
	}
	return false
}

// userTempDir is the account's temporary directory as macOS assigns it, ""
// elsewhere: the TMPDIR of the session that started the daemon may go with
// that session, so it counts only when macOS does not answer.
var userTempDir = sync.OnceValue(func() string {
	if runtime.GOOS != "darwin" {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "/usr/bin/getconf", "DARWIN_USER_TEMP_DIR").Output()
	if dir := strings.TrimSpace(string(out)); err == nil && dir != "" {
		return dir
	}
	return os.Getenv("TMPDIR")
})

// readEnvironment returns the KEY=VALUE lines of a pam_env environment file,
// none when it cannot be read.
func readEnvironment(path string) []string {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var env []string
	for line := range strings.Lines(string(data)) {
		k, v, ok := strings.Cut(strings.TrimPrefix(strings.TrimSpace(line), "export "), "=")
		if !ok || k == "" || strings.ContainsAny(k, "# \t") {
			continue
		}
		if n := len(v); n >= 2 && (v[0] == '"' || v[0] == '\'') && v[n-1] == v[0] {
			v = v[1 : n-1]
		}
		env = append(env, k+"="+v)
	}
	return env
}

func withoutServiceStart(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if k, _, _ := strings.Cut(kv, "="); !serviceStartVars[k] {
			out = append(out, kv)
		}
	}
	return out
}

// stablePath drops PATH entries made for one shell session, such as fnm's
// per-shell links.
func stablePath(v string) string {
	var out []string
	for _, dir := range filepath.SplitList(v) {
		if strings.Contains(dir, "fnm_multishells") {
			continue
		}
		out = append(out, dir)
	}
	return strings.Join(out, string(os.PathListSeparator))
}

// comparableEnv is env as stale checks see it: sorted, without session and
// volatile variables, and with a stable PATH.
func comparableEnv(env []string, volatile map[string]bool) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		if volatile[k] || sessionValue(k, v) {
			continue
		}
		if k == "PATH" {
			kv = "PATH=" + stablePath(v)
		}
		out = append(out, kv)
	}
	slices.Sort(out)
	return out
}

// differingKeys returns the keys whose comparable values differ between two
// reads, or that only one of them has.
func differingKeys(a, b []string) map[string]bool {
	values := func(env []string) map[string]string {
		m := map[string]string{}
		for _, kv := range comparableEnv(env, nil) {
			k, v, _ := strings.Cut(kv, "=")
			m[k] = v
		}
		return m
	}
	ma, mb := values(a), values(b)
	out := map[string]bool{}
	for k, v := range ma {
		if w, ok := mb[k]; !ok || w != v {
			out[k] = true
		}
	}
	for k := range mb {
		if _, ok := ma[k]; !ok {
			out[k] = true
		}
	}
	return out
}

// accountShell returns the login shell recorded for the current user. launchd
// and systemd may set SHELL to a system default that differs from it.
func accountShell() string {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	name := os.Getenv("USER")
	if name == "" {
		out, err := exec.CommandContext(ctx, "id", "-un").Output()
		if err != nil {
			return ""
		}
		name = strings.TrimSpace(string(out))
	}
	if runtime.GOOS == "darwin" {
		out, err := exec.CommandContext(ctx, "dscl", ".", "-read", "/Users/"+name, "UserShell").Output()
		if err != nil {
			return ""
		}
		sh := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(out)), "UserShell:"))
		return existingShell(sh)
	}
	out, err := exec.CommandContext(ctx, "getent", "passwd", name).Output()
	if err != nil {
		return ""
	}
	fields := strings.Split(strings.TrimSpace(string(out)), ":")
	return existingShell(fields[len(fields)-1])
}

func existingShell(sh string) string {
	if !filepath.IsAbs(sh) {
		return ""
	}
	if _, err := os.Stat(sh); err != nil {
		return ""
	}
	return sh
}

// Merge returns base with overrides applied (later keys win).
func Merge(base []string, overrides map[string]string) []string {
	idx := map[string]int{}
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		k := kv
		if before, _, ok := strings.Cut(kv, "="); ok {
			k = before
		}
		if j, ok := idx[k]; ok {
			out[j] = kv
			continue
		}
		idx[k] = len(out)
		out = append(out, kv)
	}
	for k, v := range overrides {
		if j, ok := idx[k]; ok {
			out[j] = k + "=" + v
		} else {
			idx[k] = len(out)
			out = append(out, k+"="+v)
		}
	}
	return out
}

// Lookup returns the last value for key, or an empty string if it is absent.
func Lookup(env []string, key string) string {
	for _, e := range slices.Backward(env) {
		if strings.HasPrefix(e, key+"=") {
			return e[len(key)+1:]
		}
	}
	return ""
}

// Same reports whether two environments match for stale checks.
func Same(a, b []string, volatile map[string]bool) bool {
	// A temporary agent socket on either side (such as one that an older
	// daemon kept from a read) is session state on both.
	for _, env := range [][]string{a, b} {
		if v := Lookup(env, "SSH_AUTH_SOCK"); sessionValue("SSH_AUTH_SOCK", v) && !volatile["SSH_AUTH_SOCK"] {
			volatile = maps.Clone(volatile)
			if volatile == nil {
				volatile = map[string]bool{}
			}
			volatile["SSH_AUTH_SOCK"] = true
		}
	}
	return slices.Equal(comparableEnv(a, volatile), comparableEnv(b, volatile))
}
