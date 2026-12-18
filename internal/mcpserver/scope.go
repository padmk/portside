package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/padmk/portside/internal/api"
	"github.com/padmk/portside/internal/docker"
	"github.com/padmk/portside/internal/server"
)

// scope limits the tools to the projects under some directories: their
// configured servers, the temporary copies of those servers, the
// containers those servers own, and listeners working in the directories.
// Directories are canonical (home expanded, absolute, symlinks resolved);
// no directories means every project.
type scope struct{ dirs []string }

// newScope resolves the directories given to --dir; each must exist.
func newScope(dirs []string) (scope, error) {
	var s scope
	for _, d := range dirs {
		if strings.TrimSpace(d) == "" {
			return scope{}, errors.New("--dir needs a path")
		}
		c := canonical(d)
		if st, err := os.Stat(c); err != nil || !st.IsDir() {
			return scope{}, fmt.Errorf("--dir %s: not a directory", d)
		}
		if !slices.Contains(s.dirs, c) {
			s.dirs = append(s.dirs, c)
		}
	}
	return s, nil
}

func (s scope) all() bool { return len(s.dirs) == 0 }

// holds reports whether dir lies in one of the scope's directories.
func (s scope) holds(dir string) bool {
	if s.all() {
		return true
	}
	if dir == "" {
		return false
	}
	d := canonical(dir)
	return slices.ContainsFunc(s.dirs, func(root string) bool { return inside(d, root) })
}

// The daemon can show a replacement and a retiring run under one name.
// A scoped request addresses a name, so neither record can authorize it.
func uniqueServers(views []api.View) map[string]api.View {
	byName := make(map[string]api.View, len(views))
	for _, v := range views {
		if _, seen := byName[v.Name]; seen {
			v.Removed = true
		}
		byName[v.Name] = v
	}
	for name, v := range byName {
		if v.Removed {
			delete(byName, name)
		}
	}
	return byName
}

// servers returns the names of the servers in scope among views: those
// whose directory is in it, and temporary copies of those.
func (s scope) servers(views []api.View) map[string]bool {
	byName := uniqueServers(views)
	in := map[string]bool{}
	for _, v := range byName {
		if !v.Temporary && s.holds(v.Dir) {
			in[v.Name] = true
		}
	}
	for _, v := range byName {
		if v.Temporary && (in[v.Origin] || s.holds(v.Dir)) {
			in[v.Name] = true
		}
	}
	return in
}

// owns reports whether a container belongs to a server in scope (in) by
// an assignment the scope can trust: the server's configured `projects`, or
// a Compose working directory inside the scope.
func (s scope) owns(in map[string]bool, c docker.Container) bool {
	return server.TrustedOwner(c, func(n string) bool { return in[n] }, s.holds)
}

// visible narrows a container's view to the servers in scope, so the names
// of servers outside it are not shown.
func visible(in map[string]bool, c Container) Container {
	keep := func(names []string) []string {
		return slices.DeleteFunc(slices.Clone(names), func(n string) bool { return !in[n] })
	}
	names := keep(append([]string{c.Server}, c.Shared...))
	c.Server, c.Shared = "", nil
	if len(names) > 0 {
		c.Server, c.Shared = names[0], names[1:]
	}
	c.IssueFor = keep(c.IssueFor)
	return c
}

// containers passes each of st's containers in scope to add, with its
// brief narrowed to the servers in scope.
func (s scope) containers(st api.State, add func(c docker.Container, b Container)) {
	var in map[string]bool
	if !s.all() {
		in = s.servers(st.Servers)
	}
	for _, c := range st.Docker.Containers {
		switch {
		case in == nil:
			add(c, brief(c))
		case s.owns(in, c):
			add(c, visible(in, brief(c)))
		}
	}
}

// stateInScope returns the current state and the servers in scope; in is
// nil, and no state is read, when the scope is every project.
func (t *tools) stateInScope(ctx context.Context, g target) (st api.State, in map[string]bool, err error) {
	if t.scope.all() {
		return st, nil, nil
	}
	if st, err = g.state(ctx); err != nil {
		return st, nil, err
	}
	return st, t.scope.servers(st.Servers), nil
}

// checkServer refuses a server outside the scope with the daemon's own
// error for an unknown name.
func (t *tools) checkServer(ctx context.Context, g target, name string) error {
	_, in, err := t.stateInScope(ctx, g)
	if err == nil && in != nil && !in[name] {
		err = fmt.Errorf("unknown server %q", name)
	}
	return err
}

// checkStart refuses what checkServer refuses, and a start that would
// launch a server outside the scope: the daemon first starts every server
// in the depends_on chain that does not run, so each one outside the scope
// must already be running or starting. With reuse (ensure without a
// worktree), a server that runs or starts already is reused as it is and
// the daemon starts none of its dependencies, so nothing is refused. It
// returns the state it read, nil when the scope needed none.
func (t *tools) checkStart(ctx context.Context, g target, name string, reuse bool) (*api.State, error) {
	st, in, err := t.stateInScope(ctx, g)
	if err != nil || in == nil {
		return nil, err
	}
	if !in[name] {
		return nil, fmt.Errorf("unknown server %q", name)
	}
	if reuse {
		for _, v := range st.Servers {
			if v.Name == name && (v.Status == api.Running || v.Status == api.Starting) {
				return &st, nil
			}
		}
	}
	return &st, outsideDeps(in, st.Servers, name)
}

// outsideDeps walks the transitive dependencies of name and reports the
// first one outside the scope (in) that the daemon would have to start. A
// temporary server's view carries its origin's dependencies, which name
// configured servers, as the daemon resolves them.
func outsideDeps(in map[string]bool, views []api.View, name string) error {
	byName := uniqueServers(views)
	seen := map[string]bool{name: true}
	var visit func(n string, via []string) error
	visit = func(n string, via []string) error {
		for _, d := range byName[n].DependsOn {
			if seen[d] {
				continue
			}
			seen[d] = true
			v, known := byName[d]
			live := known && (v.Status == api.Running || v.Status == api.Starting)
			if !in[d] && !live {
				through := ""
				if len(via) > 0 {
					through = " (through " + strings.Join(via, ", ") + ")"
				}
				if known && v.Oneshot {
					// Starting the task would not help: a start of name runs
					// it again.
					return fmt.Errorf("%s needs the task %s%s, which is outside this scope and which starting %s runs again; ask the user to start %s", name, d, through, name, name)
				}
				return fmt.Errorf("%s needs %s%s, which is outside this scope and not running; ask the user to start it", name, d, through)
			}
			// The daemon also starts the dependencies of a running
			// dependency when they do not run.
			if err := visit(d, append(slices.Clone(via), d)); err != nil {
				return err
			}
		}
		return nil
	}
	return visit(name, nil)
}

// containerRef pins a scoped request to the ID it checked, even if a
// replacement takes the same name before dispatch. It refuses a container
// outside the scope with the daemon's error for an unknown container. One
// the state does not list yet, as right after the daemon starts, is looked
// up through the daemon's container route, which waits for the listing and
// answers whether the engine has it, and is then checked in the new state.
func (t *tools) containerRef(ctx context.Context, g target, ref string) (string, error) {
	st, in, err := t.stateInScope(ctx, g)
	if err != nil || in == nil {
		return ref, err
	}
	find := func(st api.State) (docker.Container, bool) {
		i := slices.IndexFunc(st.Docker.Containers, func(c docker.Container) bool { return c.ID == ref || c.Name == ref })
		if i < 0 {
			return docker.Container{}, false
		}
		return st.Docker.Containers[i], true
	}
	c, ok := find(st)
	if !ok {
		if err := g.c.Do(ctx, http.MethodGet, "/api/containers/"+url.PathEscape(ref), nil, nil); err != nil {
			return "", err
		}
		if st, err = g.state(ctx); err != nil {
			return "", err
		}
		in = t.scope.servers(st.Servers)
		c, ok = find(st)
	}
	if ok && c.ID != "" && t.scope.owns(in, c) {
		return c.ID, nil
	}
	return "", fmt.Errorf("no container %q", ref)
}

// listener reports whether a listener is in scope: its process belongs to
// a server in scope (managed: another process on a server's port only bears
// its name), or it is a container's that one of them owns (by name among
// containers, through owns), or its process works in the scope.
func (s scope) listener(in map[string]bool, containers []docker.Container, l api.ListenerView) bool {
	if l.Managed && in[l.Server] {
		return true
	}
	if l.Container != nil && slices.ContainsFunc(containers, func(c docker.Container) bool { return c.Name == l.Container.Name && s.owns(in, c) }) {
		return true
	}
	return s.holds(l.Cwd)
}
