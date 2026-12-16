package supervisor

import (
	"testing"
	"time"

	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/supervisor/loop"
)

// The default stop-all bound grows with the longest configured grace, also
// of a temporary copy, and is never shorter than the default one.
func TestStopAllWaitFollowsTheLongestGrace(t *testing.T) {
	t.Parallel()
	plain := stopAllWait([]config.Server{{Name: "web"}}, nil)
	long := stopAllWait([]config.Server{{Name: "web", Stop: 30 * time.Second}}, nil)
	if want := 30*time.Second - time.Duration(loop.DefaultGrace); long-plain != want {
		t.Fatalf("a 30 s grace adds %v to the bound, want %v", long-plain, want)
	}
	copied := stopAllWait(nil, []config.Server{{Name: "web-wt", Stop: 60 * time.Second}})
	if want := 60*time.Second - time.Duration(loop.DefaultGrace); copied-plain != want {
		t.Fatalf("a copy with a 60 s grace adds %v, want %v", copied-plain, want)
	}
}
