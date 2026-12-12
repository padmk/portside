package supervisor

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/supervisor/host"
	"github.com/padmk/portside/internal/supervisor/loop"
)

// configuredDefs is what the loop reads of the configured servers.
func configuredDefs(cfg *config.Config) []loop.ServerDef {
	out := make([]loop.ServerDef, 0, len(cfg.Servers))
	for _, sv := range cfg.Servers {
		out = append(out, loopDef(cfg, sv))
	}
	return out
}

// loopDef is the part of a server's definition the loop reads, with cfg's
// top-level settings as they apply to it.
func loopDef(cfg *config.Config, sv config.Server) loop.ServerDef {
	policy := loop.RestartNo
	switch sv.Restart {
	case config.RestartOnFailure:
		policy = loop.RestartOnFailure
	case config.RestartAlways:
		policy = loop.RestartAlways
	}
	return loop.ServerDef{
		Name: sv.Name, Port: sv.Port, Restart: policy, Grace: loop.Duration(sv.Stop),
		DependsOn: slices.Clone(sv.DependsOn), Task: sv.Oneshot, Enabled: sv.Enabled,
		Digest: launchDigest(cfg, sv),
	}
}

// launchDigest stands for what a start's spec and readiness read of sv
// and of cfg's top-level settings (shell, login_env, path_prepend, and env
// merged with sv's as the launch merges them), so a reload that changes
// any of them restarts a run started from the old ones (the loop only
// compares it).
func launchDigest(cfg *config.Config, sv config.Server) string {
	h := sha256.New()
	fmt.Fprintf(h, "%q %q %d %q %q %q %d %q\n", sv.Dir, sv.Cmd, sv.Port, sv.Wrap, sv.Umask, sv.Health, sv.ReadyAfter, sv.ReadyLog)
	fmt.Fprintf(h, "%q %t %q\n", cfg.Shell, cfg.OwnEnv, cfg.PathPrepend)
	env := map[string]string{}
	maps.Copy(env, cfg.Env)
	maps.Copy(env, sv.Env)
	for _, k := range slices.Sorted(maps.Keys(env)) {
		fmt.Fprintf(h, "%q=%q\n", k, env[k])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ConfigRead is the revision of the configuration file the loop last read
// and why that read did not parse ("" when it did), published with the
// configuration itself.
func (s *Supervisor) ConfigRead() (rev, errText string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snap.Applied.Rev, s.snap.Applied.Err
}

// Config returns the configuration currently applied.
func (s *Supervisor) Config() *config.Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.appliedLocked()
}

// appliedLocked is the configuration the latest snapshot applies.
func (s *Supervisor) appliedLocked() *config.Config { return globalOf(s.snap.Applied.Global) }

// globalOf is the applied configuration the loop holds unread; nil before any
// configuration was applied.
func globalOf(h any) *config.Config {
	cfg, _ := h.(*config.Config)
	return cfg
}

// Apply swaps in a new configuration. Running servers keep running unless
// what their launch reads changed, which restarts them. Servers that
// disappeared from the file are stopped, and a name the configuration adds
// starts only once the runs it drops are gone, so a rename never runs two
// commands of one server. It returns once the configuration applies,
// before what it stops has ended.
func (s *Supervisor) Apply(cfg *config.Config) {
	s.mu.Lock()
	rev := s.snap.Applied.Rev
	s.mu.Unlock()
	s.ApplyRead(cfg, rev, "", Rename{})
}

// Rename is a rename a reload carries over (loop.Rename).
type Rename = loop.Rename

// Renaming is the rename of the configured server from to the name to,
// for the record from resolves to now. Decided before the configuration
// file changes, it lets the reload start to only when that record is
// still wanted as the reload applies, so a Stop of from that lands first
// wins.
func (s *Supervisor) Renaming(from, to string) Rename {
	return Rename{From: s.decidedRecord(from), To: to}
}

// ApplyRead applies one read of the configuration file in one loop step:
// cfg is the parsed file, or nil with errText saying why it did not parse,
// which keeps the applied configuration. rev is the revision of the bytes
// read; it is published with errText, so a reader never sees one without
// the other. rename, when set, starts the renamed server (also a disabled
// one, as a rename carries a manual start over) if its old record is
// wanted as cfg applies. It returns why that start was refused, "" when
// it was asked or none was due.
func (s *Supervisor) ApplyRead(cfg *config.Config, rev, errText string, rename Rename) string {
	return s.sendRead(s.prepareRead(cfg, rev, errText, rename))
}

// prepareRead readies the shell for the read and returns the event that
// applies it; the event is sent with sendRead.
func (s *Supervisor) prepareRead(cfg *config.Config, rev, errText string, rename Rename) func(w loop.WaiterID) loop.Event {
	var ev func(w loop.WaiterID) loop.Event
	if cfg == nil {
		ev = func(w loop.WaiterID) loop.Event { return loop.ReadStatus{Rev: rev, Err: errText, Waiter: w} }
	} else {
		s.mu.Lock()
		digests := s.reloadDigestsLocked(cfg, rename.To)
		s.mu.Unlock()
		defs := configuredDefs(cfg)
		ev = func(w loop.WaiterID) loop.Event {
			return loop.Reload{Rev: rev, Global: cfg, Servers: defs, Rename: rename, CopyDigests: digests, Waiter: w}
		}
	}
	return ev
}

// sendRead sends the event of a read prepared by prepareRead and waits for
// the step that applies it; it returns the reason its answer gives, or
// why there was none.
func (s *Supervisor) sendRead(ev func(w loop.WaiterID) loop.Event) string {
	defer s.changes.Notify()
	ch, err := s.submit(func(_ *host.Host, w loop.WaiterID) loop.Event { return ev(w) })
	if err != nil {
		return err.Error()
	}
	o, err := await(ch, time.Now().Add(requestWait)) // the reload answers in the step that applies it
	if err != nil {
		return err.Error()
	}
	return o.Err
}

// reloadDigestsLocked is what the reload of cfg reads from the shell: the new
// launch digests of the temporary copies, and the start count of start's
// record, which a queued watch restart compares. It creates no record: the
// loop's snapshot does, once the reload applies. A temporary copy keeps its
// frozen definition, but its launch reads the new global settings, which its
// Digest covers. The definitions of configured records change only when the
// published snapshot shows the new generation (see adoptLocked).
func (s *Supervisor) reloadDigestsLocked(cfg *config.Config, start string) map[string]string {
	digests := map[string]string{}
	for name, r := range s.recs {
		if r.temp != nil {
			digests[name] = launchDigest(cfg, r.cfg)
		}
	}
	if r := s.recs[start]; r != nil {
		r.starts++
	}
	return digests
}
