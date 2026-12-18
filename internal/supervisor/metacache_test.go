package supervisor

import (
	"fmt"
	"testing"

	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/supervisor/host"
	"github.com/padmk/portside/internal/supervisor/loop"
)

// A run's meta is decoded once while its text stays the same, again when
// the text differs, and entries of runs that left the snapshot are dropped.
func TestRunMetaDecodedOnce(t *testing.T) {
	t.Parallel()
	snapOf := func(runs map[loop.RunID]host.RunInfo) *host.Snapshot {
		return host.NewSnapshot(loop.AppliedConfig{Global: &config.Config{}}, nil, runs, false)
	}
	s := &Supervisor{snap: snapOf(map[loop.RunID]host.RunInfo{"a": {Meta: `{"def":{"name":"web"},"shell":"zsh"}`}})}
	first := s.metaLocked("a")
	if first == nil || first.Def.Name != "web" || first.Shell != "zsh" {
		t.Fatalf("meta = %+v", first)
	}
	if again := s.metaLocked("a"); again != first {
		t.Error("the same meta was decoded again")
	}
	if m := s.metaLocked("missing"); m != nil {
		t.Errorf("a run outside the snapshot has meta %+v", m)
	}
	s.snap = snapOf(map[loop.RunID]host.RunInfo{"a": {Meta: `{"def":{"name":"web"},"shell":"bash"}`}})
	if m := s.metaLocked("a"); m == first || m == nil || m.Shell != "bash" {
		t.Errorf("changed meta text gave %+v", m)
	}
	// A snapshot holding none of the cached runs prunes them as new runs come.
	for i := range 40 {
		id := loop.RunID(fmt.Sprintf("r%d", i))
		s.snap = snapOf(map[loop.RunID]host.RunInfo{id: {Meta: `{"shell":"sh"}`}})
		_ = s.metaLocked(id)
	}
	if n := len(s.metas); n > 34 {
		t.Errorf("%d cached metas for a snapshot of one run", n)
	}
}
