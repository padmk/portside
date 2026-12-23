// Package config loads and edits the TOML file that lists managed servers.
package config

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/padmk/portside/internal/app"
	"github.com/padmk/portside/internal/paths"
	"github.com/padmk/portside/internal/signing"
)

// AutoPortBase is the first port handed out to servers without an explicit port.
// It is 3001 rather than 3000 because 3000 is the most contested default.
const AutoPortBase = 3001

// Reserved ports are skipped by automatic assignment: 5000/7000 belong to the
// macOS AirPlay Receiver, the rest are on browsers' unsafe-port lists.
var Reserved = map[int]bool{
	3659: true, 4045: true, 5000: true, 5060: true, 5061: true, 6000: true,
	6566: true, 6665: true, 6666: true, 6667: true, 6668: true, 6669: true,
	6697: true, 7000: true, 10080: true,
}

var nameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
var projectRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// dashboardLabelRe matches the label of the dashboard's own host,
// <label>.localhost, which the daemon picks at random on a cold start. No
// server may be called that, so the proxy never shadows it.
var dashboardLabelRe = regexp.MustCompile(`^d-[0-9a-f]{24}$`)

// IsDashboardLabel reports whether label has the form of a dashboard host label.
func IsDashboardLabel(label string) bool { return dashboardLabelRe.MatchString(label) }

// NewDashboardLabel returns a random label that IsDashboardLabel accepts.
func NewDashboardLabel() string { return "d-" + signing.RandomHex(12) }

// ValidName reports whether name can be used as a server name. Names double as
// DNS labels for the <name>.localhost proxy, hence the strict alphabet.
func ValidName(name string) error {
	if name == app.ID || IsDashboardLabel(name) {
		return fmt.Errorf("name %q is reserved for the dashboard", name)
	}
	if !nameRe.MatchString(name) {
		return fmt.Errorf("invalid name %q: use lowercase letters, digits and dashes", name)
	}
	return nil
}

// Duration is a time.Duration written as a string such as "10s" in TOML;
// Text keeps that string as written.
type Duration struct {
	time.Duration
	Text string
}

func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	if err != nil {
		return err
	}
	d.Duration, d.Text = v, string(b)
	return nil
}

// durationText is a duration setting as written, "" when it is not set.
func durationText(d *Duration) string {
	if d == nil {
		return ""
	}
	return d.Text
}

// shortDuration writes d the way people do, "1m" rather than "1m0s".
func shortDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

// Restart policies.
const (
	RestartNo        = "no"
	RestartOnFailure = "on-failure"
	RestartAlways    = "always"

	// WrapAuto (the default) detects a server's tool environment and
	// WrapNone turns detection off.
	WrapAuto = "auto"
	WrapNone = "none"
)

// DefaultRestart is the restart policy of a server that sets none: a server
// comes back after a crash, while a task's failed run, such as a migration
// that may not be safe to repeat, is reported at once.
func DefaultRestart(oneshot bool) string {
	if oneshot {
		return RestartNo
	}
	return RestartOnFailure
}

// Server is one managed dev server with defaults applied and paths resolved.
type Server struct {
	Name      string
	Dir       string // absolute
	DirRaw    string // as written in the file
	Cmd       string
	Port      int  // 0 means the server does not listen on a port
	PortAuto  bool // port was assigned automatically
	Group     string
	DependsOn []string
	Projects  []string
	Env       map[string]string
	Restart   string
	Health    string // optional HTTP path probed for readiness, e.g. "/"
	Icon      string // optional absolute icon path
	Open      string // optional path appended to the URL when opening
	// Wrap selects how the command enters the project's tool environment:
	// "" or WrapAuto detects direnv, devbox, mise or a Node version file, WrapNone runs
	// it as is, anything else is a command prefix.
	Wrap    string
	Stop    time.Duration
	IconRaw string // icon as written
	Enabled bool
	// LAN says the server is meant to be reachable from other devices, so
	// listening on the network is not pointed out.
	LAN bool
	// OnCrash is the shell command run once the server has crashed for good:
	// the server's own on_crash, else the top-level one; "" runs nothing.
	OnCrash string
	// ReadyLog, when set, is a regular expression a line of the server's
	// output must match before it counts as running (checked at load).
	ReadyLog string
	// ReadyAfter is how long the process must have run before it counts as
	// running; 0 means the default (immediately with a port, 1.5 s without).
	ReadyAfter time.Duration
	// OnUnready runs once a running server has not answered for
	// UnreadyAfter (0 means DefaultUnreadyAfter), and OnRecover once a server that OnCrash or OnUnready
	// reported is ready again; like OnCrash, the server's own or the
	// top-level one, "" for none.
	OnUnready    string
	OnRecover    string
	UnreadyAfter time.Duration
	// Umask, when set, is the file mode creation mask the command runs
	// with, as octal digits such as "0007"; "" keeps the daemon's.
	Umask string
	// Oneshot makes the server a task: its command runs to completion,
	// code 0 is success, and servers that depend on it wait for that
	// instead of for readiness. A task has no port.
	Oneshot bool
	// Schedule, when set, starts the server at the times it matches in
	// local time; nil for none.
	Schedule *Schedule
	// MemoryLimit, when above zero, is how much memory the server's process
	// tree may use: a usage sample above it stops the server as a crash.
	// The server's own memory_limit, else the top-level one.
	MemoryLimit Size
	// Watch, when set, holds file patterns relative to Dir whose changes
	// restart the server; nil for none.
	Watch *Watch
	// spec is the entry as written in the file, which SpecOf returns for edits.
	spec Spec
}

// DefaultUnreadyAfter is how long a running server must go without
// answering before OnUnready runs, unless unready_after says otherwise.
const DefaultUnreadyAfter = time.Minute

// Defaults of the top-level stop_timeout and shell.
const (
	DefaultStopTimeout = 10 * time.Second
	DefaultShell       = "bash"
)

var umaskRe = regexp.MustCompile(`^0?[0-7]{3}$`)

// IsComposeCommand reports whether a server's command runs a compose stack.
func IsComposeCommand(cmd string) bool {
	c := strings.ToLower(cmd)
	for _, s := range []string{"docker compose", "docker-compose", "podman compose", "podman-compose"} {
		if strings.Contains(c, s) {
			return true
		}
	}
	return false
}

// ComposeStop is the stop timeout given to compose stacks found by discovery
// or imported, so containers can shut down cleanly.
const ComposeStop = "30s"

// Config is the parsed configuration file.
type Config struct {
	Path string
	Root string
	Port int
	// PortAuto is true when the file sets no dashboard port, so the daemon
	// may choose another one when the default is taken (kept in the state
	// directory, see daemon.SavedPort).
	PortAuto    bool
	Shell       string
	PathPrepend []string
	Env         map[string]string
	Restore     bool
	Notify      bool
	Editor      string
	Terminal    string
	StopTimeout time.Duration
	// DockerStart is the command that starts the container engine; empty
	// means the engine behind the active Docker context is detected.
	DockerStart string
	// Share lets the owner's other devices on Tailscale connect to this daemon.
	Share bool
	// OwnEnv gives servers the daemon's own environment instead of the
	// account's login-shell environment (login_env = false).
	OwnEnv  bool
	Servers []Server
	// Warnings are non-fatal problems such as duplicate ports.
	Warnings []string
}

// Server returns the server with the given name; a nil Config has none.
func (c *Config) Server(name string) (Server, bool) {
	if c == nil {
		return Server{}, false
	}
	for _, s := range c.Servers {
		if s.Name == name {
			return s, true
		}
	}
	return Server{}, false
}

// Groups returns group names in first-appearance order.
func (c *Config) Groups() []string {
	seen := map[string]bool{}
	out := []string{}
	for _, s := range c.Servers {
		if s.Group != "" && !seen[s.Group] {
			seen[s.Group] = true
			out = append(out, s.Group)
		}
	}
	return out
}

// Targets names configured servers for a bulk action: Names each a server
// or a group (both, when a server and a group share the name, every member
// of the group), Servers exact server names.
type Targets struct {
	Names, Servers []string
}

// Resolve expands t into server names, keeping config order; a name that
// matches nothing is an error.
func (c *Config) Resolve(t Targets) ([]string, error) {
	want := map[string]bool{}
	mark := func(match func(Server) bool) bool {
		found := false
		for _, s := range c.Servers {
			if match(s) {
				want[s.Name] = true
				found = true
			}
		}
		return found
	}
	for _, n := range t.Names {
		if !mark(func(s Server) bool { return s.Name == n || s.Group == n }) {
			return nil, fmt.Errorf("unknown server or group %q", n)
		}
	}
	for _, n := range t.Servers {
		if !mark(func(s Server) bool { return s.Name == n }) {
			return nil, fmt.Errorf("unknown server %q", n)
		}
	}
	var out []string
	for _, s := range c.Servers {
		if want[s.Name] {
			out = append(out, s.Name)
		}
	}
	return out, nil
}

type rawServer struct {
	Dir         string            `toml:"dir"`
	Cmd         string            `toml:"cmd"`
	Port        *int              `toml:"port"`
	Group       string            `toml:"group"`
	DependsOn   []string          `toml:"depends_on"`
	Projects    []string          `toml:"projects"`
	Env         map[string]string `toml:"env"`
	Restart     string            `toml:"restart"`
	Health      string            `toml:"health"`
	Icon        string            `toml:"icon"`
	Open        string            `toml:"open"`
	Wrap        string            `toml:"wrap"`
	StopTimeout *Duration         `toml:"stop_timeout"`
	Enabled     *bool             `toml:"enabled"`
	LAN         bool              `toml:"lan"`
	OnCrash     *string           `toml:"on_crash"`
	ReadyLog    string            `toml:"ready_log"`
	ReadyAfter  *Duration         `toml:"ready_after"`
	OnUnready   *string           `toml:"on_unready"`
	OnRecover   *string           `toml:"on_recover"`
	UnreadyAft  *Duration         `toml:"unready_after"`
	Umask       *string           `toml:"umask"`
	Oneshot     bool              `toml:"oneshot"`
	Schedule    string            `toml:"schedule"`
	MemoryLimit *string           `toml:"memory_limit"`
	Watch       []string          `toml:"watch"`
}

type rawConfig struct {
	Root        string               `toml:"root"`
	Port        int                  `toml:"port"`
	Shell       string               `toml:"shell"`
	Path        []string             `toml:"path"`
	Env         map[string]string    `toml:"env"`
	Restore     *bool                `toml:"restore"`
	Notify      *bool                `toml:"notify"`
	Editor      string               `toml:"editor"`
	Terminal    string               `toml:"terminal"`
	StopTimeout *Duration            `toml:"stop_timeout"`
	DockerStart string               `toml:"docker_start"`
	Share       bool                 `toml:"share"`
	OnCrash     string               `toml:"on_crash"`
	OnUnready   string               `toml:"on_unready"`
	OnRecover   string               `toml:"on_recover"`
	UnreadyAft  *Duration            `toml:"unready_after"`
	Umask       string               `toml:"umask"`
	LoginEnv    *bool                `toml:"login_env"`
	MemoryLimit *string              `toml:"memory_limit"`
	Servers     map[string]rawServer `toml:"servers"`
}

// ErrNotFound is returned when the configuration file does not exist.
var ErrNotFound = errors.New("config file not found")

// Load reads and validates the configuration at path.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s (run `%s init`)", ErrNotFound, path, app.ID)
	}
	if err != nil {
		return nil, err
	}
	return Parse(path, data)
}

// Parse validates configuration text. path is used for messages and relative paths.
func Parse(path string, data []byte) (*Config, error) { return parse(path, data, nil) }

// dashboardPort returns the dashboard port for a configured value: the default when unset,
// an error when outside 1-65535.
func dashboardPort(port int) (int, error) {
	if port == 0 {
		return app.DefaultPort, nil
	}
	if port < 1 || port > 65535 {
		return 0, fmt.Errorf("dashboard port %d out of range", port)
	}
	return port, nil
}

// caseDuplicates refuses two settings whose keys differ only in case, such
// as cmd and Cmd in one server's table: the decoder sets the same field from
// both, so which one wins is not defined. Keys of maps such as env keep
// their case and may differ in it.
func caseDuplicates(meta toml.MetaData) error {
	seen := map[string]string{}
	for _, k := range meta.Keys() {
		if len(k) != 1 && (len(k) != 3 || k[0] != "servers") {
			continue
		}
		id := strings.Join(k[:len(k)-1], "\x00") + "\x00" + strings.ToLower(k[len(k)-1])
		if prev, ok := seen[id]; ok {
			return fmt.Errorf("%s and %s are the same setting; keep one", prev, k)
		}
		seen[id] = k.String()
	}
	return nil
}

// parse is Parse with automatic ports that also skip the ports avoid reports.
func parse(path string, data []byte, avoid func(port int) bool) (*Config, error) {
	var raw rawConfig
	meta, err := toml.Decode(string(data), &raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := caseDuplicates(meta); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	port, err := dashboardPort(raw.Port)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	unreadyAfter, err := checkUnreadyAfter(raw.UnreadyAft, DefaultUnreadyAfter)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	umask, err := checkUmask(raw.Umask)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	memLimit, err := memoryLimit(raw.MemoryLimit, Size{})
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	root, rootMissing := resolveDir(filepath.Dir(path), false, raw.Root)
	cfg := &Config{
		Path:        path,
		Root:        root,
		Port:        port,
		PortAuto:    raw.Port == 0,
		Shell:       cmp.Or(raw.Shell, DefaultShell),
		Env:         raw.Env,
		Restore:     orTrue(raw.Restore),
		Notify:      orTrue(raw.Notify),
		Editor:      strings.TrimSpace(raw.Editor),
		Terminal:    strings.TrimSpace(raw.Terminal),
		StopTimeout: durationOr(raw.StopTimeout, DefaultStopTimeout),
		DockerStart: strings.TrimSpace(raw.DockerStart),
		Share:       raw.Share,
		OwnEnv:      !orTrue(raw.LoginEnv),
	}
	for _, p := range raw.Path {
		cfg.PathPrepend = append(cfg.PathPrepend, paths.ExpandHome(p))
	}
	if keys := unknownKeys(meta); len(keys) > 0 {
		cfg.Warnings = append(cfg.Warnings, "unknown keys ignored: "+strings.Join(keys, ", "))
	}

	explicit := map[int]string{}
	for _, name := range serverNames(meta) {
		if name == app.ID {
			cfg.Warnings = append(cfg.Warnings, fmt.Sprintf("%s: name is reserved for the dashboard; rename this server to use its alias", name))
		} else if err := ValidName(name); err != nil {
			return nil, fmt.Errorf("%s: [servers.%s]: %w", path, name, err)
		}
		r := raw.Servers[name]
		if strings.TrimSpace(r.Cmd) == "" {
			return nil, fmt.Errorf("%s: [servers.%s]: cmd is required", path, name)
		}
		dir, _ := resolveDir(root, rootMissing, r.Dir)
		s := Server{
			Name:         name,
			DirRaw:       r.Dir,
			Cmd:          r.Cmd,
			Group:        r.Group,
			DependsOn:    r.DependsOn,
			Projects:     r.Projects,
			Env:          r.Env,
			Restart:      r.Restart,
			Health:       r.Health,
			Open:         r.Open,
			Wrap:         strings.TrimSpace(r.Wrap),
			Dir:          dir,
			IconRaw:      r.Icon,
			Stop:         durationOr(r.StopTimeout, cfg.StopTimeout),
			UnreadyAfter: unreadyAfter,
			MemoryLimit:  memLimit,
			Umask:        umask,
			Enabled:      orTrue(r.Enabled),
			LAN:          r.LAN,
			OnCrash:      orGlobal(r.OnCrash, raw.OnCrash),
			OnUnready:    orGlobal(r.OnUnready, raw.OnUnready),
			OnRecover:    orGlobal(r.OnRecover, raw.OnRecover),
			Oneshot:      r.Oneshot,
		}
		if err := s.applySettings(path, r); err != nil {
			return nil, err
		}
		if r.MemoryLimit != nil && s.MemoryLimit.Bytes > 0 && IsComposeCommand(s.Cmd) {
			cfg.Warnings = append(cfg.Warnings, fmt.Sprintf("%s: memory_limit covers only the compose command's own processes, not its containers; set memory limits in the compose file", name))
		}
		if err := cfg.registerPort(&s, r.Port, explicit); err != nil {
			return nil, err
		}
		cfg.Servers = append(cfg.Servers, s)
	}

	cfg.assignPorts(explicit, avoid)
	if err := checkDeps(cfg); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

func unknownKeys(meta toml.MetaData) []string {
	var keys []string
	for _, k := range meta.Undecoded() {
		if len(k) >= 3 && k[0] == "servers" && k[2] == "env" {
			continue // env maps are free-form
		}
		keys = append(keys, k.String())
	}
	return keys
}

// Keep servers in file order: map iteration order is random.
func serverNames(meta toml.MetaData) []string {
	var order []string
	seen := map[string]bool{}
	for _, k := range meta.Keys() {
		if len(k) >= 2 && k[0] == "servers" && !seen[k[1]] {
			seen[k[1]] = true
			order = append(order, k[1])
		}
	}
	return order
}

// applySettings validates the server's options and replaces inherited values
// only where the server specifies its own.
func (s *Server) applySettings(path string, r rawServer) error {
	invalid := func(err error) error { return fmt.Errorf("%s: [servers.%s]: %w", path, s.Name, err) }
	var err error
	if s.UnreadyAfter, err = checkUnreadyAfter(r.UnreadyAft, s.UnreadyAfter); err != nil {
		return invalid(err)
	}
	if s.MemoryLimit, err = memoryLimit(r.MemoryLimit, s.MemoryLimit); err != nil {
		return invalid(err)
	}
	if r.Umask != nil {
		if s.Umask, err = checkUmask(*r.Umask); err != nil {
			return invalid(err)
		}
	}
	if strings.TrimSpace(r.Schedule) != "" {
		if s.Schedule, err = ParseSchedule(r.Schedule); err != nil {
			return fmt.Errorf("%s: [servers.%s]: schedule %q: %w", path, s.Name, r.Schedule, err)
		}
	}
	if s.Watch, err = ParseWatch(r.Watch); err != nil {
		return invalid(err)
	}
	if r.ReadyLog != "" {
		if _, err := regexp.Compile(r.ReadyLog); err != nil {
			return fmt.Errorf("%s: [servers.%s]: ready_log: %w", path, s.Name, err)
		}
		s.ReadyLog = r.ReadyLog
	}
	s.ReadyAfter = durationOr(r.ReadyAfter, 0)
	if s.ReadyAfter < 0 {
		return invalid(errors.New("ready_after must not be negative"))
	}
	projects := map[string]bool{}
	for _, project := range s.Projects {
		if !projectRe.MatchString(project) || projects[project] {
			return fmt.Errorf("%s: [servers.%s]: projects must contain unique compose project names (lowercase letters, digits, dashes and underscores)", path, s.Name)
		}
		projects[project] = true
	}
	if r.Icon != "" {
		s.Icon = paths.ExpandHome(r.Icon)
		if !filepath.IsAbs(s.Icon) {
			s.Icon = filepath.Join(s.Dir, s.Icon)
		}
	}
	switch s.Restart {
	case "":
		s.Restart = DefaultRestart(r.Oneshot)
	case RestartNo, RestartOnFailure, RestartAlways:
	default:
		return fmt.Errorf("%s: [servers.%s]: restart must be no, on-failure or always", path, s.Name)
	}
	if err := checkOneshot(r, *s); err != nil {
		return invalid(err)
	}
	s.spec = writtenSpec(s.Name, r, s.Restart)
	return nil
}

// registerPort checks explicit ports in file order. A missing port requests
// automatic assignment for a server, while an explicit zero disables it.
func (cfg *Config) registerPort(s *Server, port *int, explicit map[int]string) error {
	if port == nil {
		s.PortAuto = !s.Oneshot
		return nil
	}
	s.Port = *port
	if s.Port == 0 {
		return nil
	}
	if s.Port < 0 || s.Port > 65535 {
		return fmt.Errorf("%s: [servers.%s]: port %d out of range", cfg.Path, s.Name, s.Port)
	}
	if s.Port == cfg.Port {
		return fmt.Errorf("%s: [servers.%s]: port %d is the daemon's own port", cfg.Path, s.Name, s.Port)
	}
	if other, dup := explicit[s.Port]; dup {
		cfg.Warnings = append(cfg.Warnings, fmt.Sprintf("port %d is used by both %s and %s", s.Port, other, s.Name))
	}
	explicit[s.Port] = s.Name
	if Reserved[s.Port] {
		cfg.Warnings = append(cfg.Warnings, fmt.Sprintf("%s: port %d is reserved by the OS or blocked by browsers", s.Name, s.Port))
	}
	return nil
}

func (cfg *Config) assignPorts(explicit map[int]string, avoid func(int) bool) {
	// Automatic ports: lowest free port from AutoPortBase, in file order.
	next := AutoPortBase
	for i := range cfg.Servers {
		if !cfg.Servers[i].PortAuto {
			continue
		}
		for Reserved[next] || explicit[next] != "" || next == cfg.Port || (avoid != nil && avoid(next)) {
			next++
		}
		cfg.Servers[i].Port = next
		next++
	}
}

// resolveDir is dir with ~ and $VARS replaced, relative to base. With a
// variable that is not set it is a directory in base named like the
// variable, which does not exist: left out, "$PROJECT" would name base and
// "$PROJECT/.." its parent, and a command would run there. A daemon that
// launchd started lacks the variables of the user's terminal. missing says
// that dir is such a directory; one relative to a missing base is that base.
func resolveDir(base string, baseMissing bool, dir string) (resolved string, missing bool) {
	unset := ""
	os.Expand(dir, func(k string) string {
		if _, set := os.LookupEnv(k); !set && unset == "" {
			unset = "${" + k + "}"
		}
		return ""
	})
	if unset != "" {
		return filepath.Join(base, unset), true
	}
	dir = paths.ExpandHome(dir)
	if filepath.IsAbs(dir) {
		return dir, false
	}
	if dir == "" || baseMissing {
		return base, baseMissing
	}
	return filepath.Join(base, dir), false
}

func orTrue(b *bool) bool { return b == nil || *b }

func durationOr(d *Duration, def time.Duration) time.Duration {
	if d == nil {
		return def
	}
	return d.Duration
}

// checkOneshot refuses settings a task (oneshot = true) cannot use: it has
// no port, and it is done when it exits with code 0, not when it answers.
func checkOneshot(r rawServer, s Server) error {
	if !s.Oneshot {
		return nil
	}
	switch {
	case r.Port != nil && *r.Port != 0:
		return errors.New("a oneshot task has no port; remove port")
	case r.Health != "":
		return errors.New("health does not apply to oneshot = true: a task is done when it exits with code 0")
	case r.ReadyLog != "":
		return errors.New("ready_log does not apply to oneshot = true: a task is done when it exits with code 0")
	case r.ReadyAfter != nil:
		return errors.New("ready_after does not apply to oneshot = true: a task is done when it exits with code 0")
	case s.Restart == RestartAlways:
		return errors.New(`restart = "always" does not apply to oneshot = true; use "on-failure"`)
	}
	return nil
}

// orGlobal is a server's hook command: its own when set, even to "", else
// the top-level one.
func orGlobal(own *string, global string) string {
	if own != nil {
		return strings.TrimSpace(*own)
	}
	return strings.TrimSpace(global)
}

func checkUnreadyAfter(d *Duration, def time.Duration) (time.Duration, error) {
	v := durationOr(d, def)
	if v <= 0 {
		return 0, errors.New("unready_after must be positive")
	}
	return v, nil
}

// checkUmask accepts "" or three or four octal digits, such as "0007".
func checkUmask(v string) (string, error) {
	v = strings.TrimSpace(v)
	if v != "" && !umaskRe.MatchString(v) {
		return "", fmt.Errorf("umask must be octal digits such as \"0007\", not %q", v)
	}
	return v, nil
}

func checkDeps(cfg *Config) error {
	byName := map[string]Server{}
	for _, s := range cfg.Servers {
		byName[s.Name] = s
	}
	for _, s := range cfg.Servers {
		for _, d := range s.DependsOn {
			if _, ok := byName[d]; !ok {
				return fmt.Errorf("[servers.%s]: depends_on refers to unknown server %q", s.Name, d)
			}
		}
	}
	// Detect cycles with a DFS.
	state := map[string]int{} // 0 new, 1 visiting, 2 done
	var visit func(string) error
	visit = func(n string) error {
		switch state[n] {
		case 1:
			return fmt.Errorf("dependency cycle through %q", n)
		case 2:
			return nil
		}
		state[n] = 1
		for _, d := range byName[n].DependsOn {
			if err := visit(d); err != nil {
				return err
			}
		}
		state[n] = 2
		return nil
	}
	for _, n := range slices.Sorted(maps.Keys(byName)) {
		if err := visit(n); err != nil {
			return err
		}
	}
	return nil
}

// FreePort returns the lowest unused, unreserved port at or above AutoPortBase.
func (c *Config) FreePort(inUse func(int) bool) int {
	used := map[int]bool{c.Port: true}
	for _, s := range c.Servers {
		used[s.Port] = true
	}
	for p := AutoPortBase; p < 65535; p++ {
		if used[p] || Reserved[p] || (inUse != nil && inUse(p)) {
			continue
		}
		return p
	}
	return 0
}
