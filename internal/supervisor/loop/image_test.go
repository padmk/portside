package loop

import (
	"testing"

	"github.com/padmk/portside/internal/supervisor/runview"
)

// The state keeps its own copy of the image it was given: a change to the
// caller's slices after New changes nothing the state later compares or
// writes.
func TestNewKeepsItsOwnImage(t *testing.T) {
	img := &Image{
		Wanted:  []RecordID{"r1"},
		Servers: []ImageServer{{ID: "r1", Name: "web", Status: Running}},
		Applied: []RunID{"e1-1"},
		Copies:  []ImageCopy{{Origin: "web", Def: ServerDef{Name: "web-wt", DependsOn: []string{"db"}}, Wanted: true}},
		Boot:    "b1",
	}
	cfg := Config{Servers: []ServerDef{{Name: "web", Enabled: true}}, Epoch: "e", Boot: "b1"}
	s, _ := New(cfg, img, []runview.Found{})
	img.Wanted[0] = "r9"
	img.Servers[0].Status = Stopped
	img.Applied[0] = "e9-9"
	img.Copies[0].Def.DependsOn[0] = "x"
	if got := s.save.committed; got.Wanted[0] != "r1" || got.Servers[0].Status != Running ||
		got.Applied[0] != "e1-1" || got.Copies[0].Def.DependsOn[0] != "db" {
		t.Fatalf("the state's committed image follows the caller's slices: %+v", got)
	}
}
