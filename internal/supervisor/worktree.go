package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/paths"
	"github.com/padmk/portside/internal/ports"
	"github.com/padmk/portside/internal/supervisor/loop"
)

// Temporary servers run a configured server's command in another checkout
// (a registered git worktree of the same repository). They are kept in state
// only, never written to the config file, and named <origin>--<worktree>.
// A copy's definition is the origin's when the copy was created: later
// config changes leave it alone, and it is removed with its origin. A
// copy survives a daemon restart, but not a reboot unless its run does;
// the next ensure for the worktree creates it again.

// temporary describes a temporary server; it is persisted in the state file.
type temporary struct {
	Origin   string `json:"origin"`   // the configured server it copies
	Worktree string `json:"worktree"` // top directory of the checkout it runs in
	Rel      string `json:"rel"`      // the origin's directory relative to its checkout
	// Config is the copy's definition, frozen at creation except for its
	// port, which a move changes.
	Config config.Server `json:"config"`
}

// decodeTemporary reads a copy's definition as the loop keeps it.
func decodeTemporary(raw string) (*temporary, error) {
	var t temporary
	if err := json.Unmarshal([]byte(raw), &t); err != nil {
		return nil, err
	}
	return &t, nil
}

// definition is t as the loop keeps it: opaque to it, read back by the shell.
func (t *temporary) definition() (string, error) {
	raw, err := json.Marshal(t)
	return string(raw), err
}

// TemporarySeparator joins a configured server's name and a worktree label
// in a temporary server's name; it keeps the name a valid host label.
const TemporarySeparator = "--"

// PruneInterval is how often temporary servers are checked for a checkout
// that no longer exists.
const PruneInterval = 10 * time.Second

// checkout is a git working tree: its top directory, its own git
// directory and the git directory shared by every worktree of the
// repository.
type checkout struct{ top, gitDir, common string }

// registered reports whether the checkout is one of the repository's own
// worktrees: the main one, whose git directory is the shared one in its top
// directory, or a linked one, whose git directory is an entry in
// <common>/worktrees whose gitdir file points back to the checkout. A
// directory whose hand-written .git file merely points into the repository
// is neither.
func (c checkout) registered() bool {
	if c.gitDir == c.common {
		return realDir(filepath.Dir(c.common)) == c.top
	}
	if filepath.Dir(c.gitDir) != filepath.Join(c.common, "worktrees") {
		return false
	}
	back, err := os.ReadFile(filepath.Join(c.gitDir, "gitdir"))
	if err != nil {
		return false
	}
	link := filepath.Clean(strings.TrimSpace(string(back)))
	return filepath.Base(link) == ".git" && realDir(filepath.Dir(link)) == c.top
}

// gitCheckout asks git for the checkout containing dir, giving up at
// deadline.
func gitCheckout(git, dir string, deadline time.Time) (checkout, error) {
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	cmd := exec.CommandContext(ctx, git, "-C", dir, "rev-parse", "--path-format=absolute", "--show-toplevel", "--absolute-git-dir", "--git-common-dir")
	// A child of git that keeps its output open does not hold the answer
	// past the deadline.
	cmd.WaitDelay = 100 * time.Millisecond
	// Repository variables of the daemon's own environment must not
	// redirect the lookup.
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_DIR=") && !strings.HasPrefix(kv, "GIT_WORK_TREE=") && !strings.HasPrefix(kv, "GIT_COMMON_DIR=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return checkout{}, errCheckoutDeadline
	}
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			return checkout{}, errors.New(strings.TrimSpace(string(ee.Stderr)))
		}
		return checkout{}, err
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != 3 {
		return checkout{}, fmt.Errorf("unexpected git output for %s", dir)
	}
	return checkout{top: realDir(lines[0]), gitDir: realDir(lines[1]), common: realDir(lines[2])}, nil
}

// realDir resolves symlinks (on macOS /tmp is /private/tmp), so paths from
// git and from the config compare equal.
func realDir(p string) string {
	p = filepath.Clean(p)
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

func within(path, dir string) bool {
	return path == dir || strings.HasPrefix(path, dir+string(filepath.Separator))
}

var labelJunk = regexp.MustCompile(`[^a-z0-9]+`)

// worktreeLabel turns a checkout's folder name into a short host-label part.
func worktreeLabel(top string) string {
	l := labelJunk.ReplaceAllString(strings.ToLower(filepath.Base(top)), "-")
	l = strings.Trim(l, "-")
	if len(l) > 20 {
		l = strings.Trim(l[:20], "-")
	}
	if l == "" {
		l = "worktree"
	}
	return l
}

// temporaryName names origin's copy for the checkout at top. The result is a
// valid server name (and DNS label) that taken does not report.
func temporaryName(origin, top string, taken func(string) bool) string {
	label := worktreeLabel(top)
	join := func(suffix string) string {
		base := origin
		if over := len(base) + len(TemporarySeparator) + len(suffix) - 63; over > 0 {
			base = strings.TrimRight(base[:max(len(base)-over, 1)], "-")
		}
		return base + TemporarySeparator + suffix
	}
	name := join(label)
	for i := 2; taken(name) || config.ValidName(name) != nil; i++ {
		name = join(fmt.Sprintf("%s-%d", label, i))
	}
	return name
}

// temporaryConfig derives the configuration of a temporary server named
// name, running in rel below worktree, from its origin. port is its port
// when the origin has one.
func temporaryConfig(origin config.Server, name, worktree, rel string, port int) config.Server {
	sv := origin
	sv.Name = name
	sv.Dir = filepath.Join(worktree, rel)
	sv.DirRaw = sv.Dir
	sv.PortAuto = false
	if origin.Port > 0 {
		sv.Port = port
	} else {
		sv.Port = 0
	}
	if origin.Icon != "" {
		if within(origin.Icon, origin.Dir) {
			if rel, err := filepath.Rel(origin.Dir, origin.Icon); err == nil {
				sv.Icon = filepath.Join(sv.Dir, rel)
			}
		}
	}
	return sv
}

// errCheckoutDeadline is a checkout that could not be resolved before the
// request's deadline.
var errCheckoutDeadline = errors.New("finding the checkout took longer than the request's timeout")

// ForCheckout returns the server that runs name in the checkout containing
// dir: name itself for its own checkout, otherwise a temporary copy, created
// on first use with a free port. dir must be a checkout of the repository
// name runs from. It gives up at deadline: a copy whose addition was
// already asked for may still appear (L3).
func (s *Supervisor) ForCheckout(name, dir string, deadline time.Time) (string, error) {
	s.mu.Lock()
	sv, ok := s.appliedLocked().Server(name)
	s.mu.Unlock()
	if !ok {
		return "", fmt.Errorf("unknown server %q", name)
	}
	dir = paths.ExpandHome(dir)
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("dir must be an absolute path, got %q", dir)
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return "", fmt.Errorf("directory not found: %s", paths.ShortenHome(dir))
	}
	git := s.LookPath("git")
	if git == "" {
		git = "git"
	}
	want, err := gitCheckout(git, dir, deadline)
	if errors.Is(err, errCheckoutDeadline) {
		return "", err
	}
	if err != nil {
		if within(realDir(dir), realDir(sv.Dir)) {
			return name, nil
		}
		return "", fmt.Errorf("%s is not a git checkout, so it cannot run a copy of %s: %w", paths.ShortenHome(dir), name, err)
	}
	orig, err := gitCheckout(git, sv.Dir, deadline)
	if errors.Is(err, errCheckoutDeadline) {
		return "", err
	}
	if err != nil {
		return "", fmt.Errorf("%s does not run in a git checkout (%s), so it has no copies for other checkouts", name, paths.ShortenHome(sv.Dir))
	}
	if want.top == orig.top {
		return name, nil
	}
	if want.common != orig.common || !want.registered() {
		return "", fmt.Errorf("%s is not a worktree of the repository %s runs from (%s); only its linked git worktrees can run a copy", paths.ShortenHome(want.top), name, paths.ShortenHome(orig.top))
	}
	rel := "."
	if dir := realDir(sv.Dir); within(dir, orig.top) {
		if r, err := filepath.Rel(orig.top, dir); err == nil {
			rel = r
		}
	}
	return s.addTemporary(sv, want.top, rel, deadline)
}

// addTemporary returns origin's temporary server for the checkout at top,
// creating it if there is none: the name and the port are chosen under
// tempMu, which keeps other copies from taking them meanwhile, and the
// copy is added in one loop step, answered by deadline.
func (s *Supervisor) addTemporary(origin config.Server, top, rel string, deadline time.Time) (string, error) {
	s.tempMu.Lock()
	defer s.tempMu.Unlock()

	s.mu.Lock()
	if name := s.copyOfLocked(origin.Name, top); name != "" {
		port := s.recs[name].cfg.Port
		v, _ := s.snap.view(name)
		claimed := v.Run == "" && port > 0 && claimsPort(s.appliedLocked(), port)
		s.mu.Unlock()
		if claimed {
			// L39: the config gave a stopped copy's port away; the copy
			// keeps it and refuses to start on it.
			return "", portBusyError{msg: fmt.Sprintf("%s: port %d is now configured for another server; dismiss %s and ensure again", ErrPortBusy.Error(), port, name)}
		}
		return name, nil
	}
	cfg := s.appliedLocked()
	used := s.usedPortsLocked(cfg)
	s.mu.Unlock()

	port := 0
	if origin.Port > 0 {
		// Probing runs without the lock; tempMu keeps other copies from
		// picking the same port meanwhile.
		port = cfg.FreePort(func(p int) bool { return used[p] || ports.Listening(p) })
		if port == 0 {
			return "", errors.New("no free port for a temporary server")
		}
	}

	s.mu.Lock()
	if cur, ok := s.appliedLocked().Server(origin.Name); ok {
		origin = cur
	} else {
		s.mu.Unlock()
		return "", fmt.Errorf("unknown server %q", origin.Name)
	}
	name := temporaryName(origin.Name, top, func(n string) bool {
		_, configured := s.appliedLocked().Server(n)
		_, known := s.snap.view(n)
		return configured || known || s.recs[n] != nil
	})
	t := &temporary{Origin: origin.Name, Worktree: top, Rel: rel}
	t.Config = temporaryConfig(origin, name, top, rel, port)
	s.mu.Unlock()
	if err := s.addCopy(t, deadline); err != nil {
		return "", err
	}
	return name, nil
}

// addCopy adds t, a temporary copy of origin, to the loop, waiting for
// its answer until deadline. The shell's record of it is taken from the
// snapshot the loop publishes with the copy.
func (s *Supervisor) addCopy(t *temporary, deadline time.Time) error {
	raw, err := t.definition()
	if err != nil {
		return err
	}
	s.mu.Lock()
	def := loopDef(s.appliedLocked(), t.Config)
	s.mu.Unlock()
	ch, err := s.submit(func(_ *host, w loop.WaiterID) loop.Event {
		return loop.AddCopy{Origin: t.Origin, Def: def, Definition: raw, Waiter: w}
	})
	var o loop.Outcome
	if err == nil {
		o, err = await(ch, deadline)
	}
	if err == nil {
		err = s.outcomeErr(o)
	}
	return err
}

// copyOfLocked returns the temporary copy of origin for the checkout at
// top, "" for none.
func (s *Supervisor) copyOfLocked(origin, top string) string {
	for _, v := range s.snap.Views {
		if r := s.recs[v.Name]; r != nil && r.temp != nil && !v.Dropped && r.temp.Origin == origin && r.temp.Worktree == top {
			return v.Name
		}
	}
	return ""
}

// usedPortsLocked lists every port a server is configured with or runs on.
func (s *Supervisor) usedPortsLocked(cfg *config.Config) map[int]bool {
	used := map[int]bool{}
	used[cfg.Port] = true
	for _, sv := range cfg.Servers {
		used[sv.Port] = true
	}
	for _, r := range s.recs {
		used[r.cfg.Port] = true
	}
	for _, info := range s.snap.Runs {
		used[info.Port] = true
	}
	delete(used, 0)
	return used
}

// IsTemporary reports whether name is a temporary server.
func (s *Supervisor) IsTemporary(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.currentLocked(name)
	return r != nil && r.temp != nil
}

// currentLocked is the record name resolves to, nil for none.
func (s *Supervisor) currentLocked(name string) *rec {
	if v, ok := s.snap.view(name); ok && !v.Dropped {
		return s.recs[name]
	}
	return nil
}

// HeldPorts reports the ports automatic ports in the config must skip:
// those temporary servers are assigned, and those every live run was
// launched on, a run an earlier daemon left included.
func (s *Supervisor) HeldPorts() func(port int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	used := map[int]bool{}
	for _, v := range s.snap.Views {
		if r := s.recs[v.Name]; r != nil && r.temp != nil && !v.Dropped {
			used[r.cfg.Port] = true
		}
	}
	for _, info := range s.snap.Runs {
		used[info.Port] = true
	}
	delete(used, 0)
	return func(port int) bool { return used[port] }
}

// SavedTemporaryPorts reports the ports of the temporary servers saved in
// stateDir, for use before a supervisor exists.
func SavedTemporaryPorts(stateDir string) func(port int) bool {
	st, _, _ := readStateFile(statePath(stateDir)) // an unreadable file saves no ports
	used := map[int]bool{}
	for _, t := range st.Temporary {
		// readStateFile decoded every definition, so none is skipped here.
		if d, err := decodeTemporary(string(t.Definition)); err == nil {
			used[d.Config.Port] = true
		}
	}
	return func(port int) bool { return used[port] }
}

// Definitions returns the definitions of configured and temporary servers,
// each temporary server after its origin.
func (s *Supervisor) Definitions() []config.Server {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []config.Server
	for _, v := range s.snap.Views {
		if r := s.recs[v.Name]; r != nil && !v.Dropped {
			out = append(out, r.cfg)
		}
	}
	return out
}

// Lookup returns the definition of any server the supervisor knows,
// configured or temporary.
func (s *Supervisor) Lookup(name string) (config.Server, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r := s.currentLocked(name); r != nil {
		return r.cfg, true
	}
	return config.Server{}, false
}

// Known says the loop holds a record of name: a configured server, a
// temporary copy, or a removed record that still holds a run. A stop by
// name reaches each of them.
func (s *Supervisor) Known(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.snap == nil {
		return false
	}
	for _, v := range s.snap.Views {
		if v.Name == name {
			return true
		}
	}
	return false
}

// pruneTemporary dismisses temporary servers whose checkout no longer
// exists.
func (s *Supervisor) pruneTemporary() {
	type copyAt struct {
		id             loop.RecordID
		name, worktree string
	}
	var copies []copyAt
	s.mu.Lock()
	for _, v := range s.snap.Views {
		if r := s.recs[v.Name]; r != nil && r.temp != nil && !v.Dropped {
			copies = append(copies, copyAt{v.ID, v.Name, r.temp.Worktree})
		}
	}
	s.mu.Unlock()
	// The checkouts are looked up without the lock: a file system may be
	// slow to answer.
	for _, c := range copies {
		if _, err := os.Stat(c.worktree); !errors.Is(err, os.ErrNotExist) {
			continue
		}
		// Dismissal is for the copy that was checked: the loop refuses it
		// for a copy of the name that replaced it. A surviving copy stays
		// registered for the next prune or explicit stop.
		_ = s.stop(c.name, c.id, "", true)
	}
}

// claimsPort says cfg gives port to the daemon or to a configured server.
func claimsPort(cfg *config.Config, port int) bool {
	if cfg.Port == port {
		return true
	}
	return slices.ContainsFunc(cfg.Servers, func(sv config.Server) bool { return sv.Port == port })
}
