package shellenv

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/padmk/portside/internal/config"
)

func TestWrapWords(t *testing.T) {
	cases := map[string][]string{
		"nix develop -c":                  {"nix", "develop", "-c"},
		`env GREETING="hello world"`:      {"env", "GREETING=hello world"},
		`env 'A=it is' B=x`:               {"env", "A=it is", "B=x"},
		`/opt/my\ tools/run --flag`:       {"/opt/my tools/run", "--flag"},
		`env A="say \"hi\" \$HOME \\ \x"`: {"env", `A=say "hi" $HOME \ \x`},
		`env A=$HOME`:                     {"env", "A=$HOME"},
		"  spaced\tout  ":                 {"spaced", "out"},
		`env A=''`:                        {"env", "A="},
		`env ''`:                          {"env", ""},
	}
	for in, want := range cases {
		got, err := wrapWords(in)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("wrapWords(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{`env "A=b`, `env 'A=b`, `env A\`, "   "} {
		if got, err := wrapWords(in); err == nil {
			t.Errorf("wrapWords(%q) = %q, want an error", in, got)
		}
	}
}

// A custom wrap keeps a quoted word whole; one with an unclosed quote runs
// the command without it and says why.
func TestCustomWrapQuotedWords(t *testing.T) {
	env := []string{"PATH=/usr/bin:/bin"}
	sv := config.Server{Name: "web", Dir: t.TempDir(), Cmd: "true", Wrap: `env GREETING="hello world"`}
	t1, _ := chooseTool(context.Background(), sv, env, "/bin/sh")
	if t1.name != "custom" || len(t1.prefix) != 2 || !strings.HasSuffix(t1.prefix[0], "/env") || t1.prefix[1] != "GREETING=hello world" {
		t.Errorf("quoted wrap: %+v", t1)
	}
	sv.Wrap = "GREETING=hello"
	missing, _ := chooseTool(context.Background(), sv, env, "/bin/sh")
	if missing.used() || !strings.Contains(missing.note, "not found") || strings.Contains(missing.note, "hello") {
		t.Error("missing wrap command should report the error without its value")
	}
	sv.Wrap = `env GREETING="hello`
	t2, _ := chooseTool(context.Background(), sv, env, "/bin/sh")
	if t2.used() || !strings.Contains(t2.note, "unclosed quote") || strings.Contains(t2.note, "hello") {
		t.Errorf("unclosed quote: %+v", t2)
	}
}
