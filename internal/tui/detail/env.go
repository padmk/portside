package detail

import (
	"sort"
	"strings"

	"github.com/charmbracelet/x/ansi"

	"github.com/padmk/portside/internal/config"
	"github.com/padmk/portside/internal/tui/ui"
	"github.com/padmk/portside/internal/viewfmt"
)

// isSecretEnv and secretMask are the shared rule (viewfmt.SecretEnv).
var isSecretEnv = viewfmt.SecretEnv

const secretMask = viewfmt.SecretMask

// envLayout puts the variables' names left-aligned before " = ".
func envLayout(spec config.Spec) layout {
	w := 0
	for k := range spec.Env {
		w = max(w, ansi.StringWidth(viewfmt.PlainText(k)))
	}
	return layout{labelW: min(w, 30), sep: " = "}
}

// envFields are the configured variables by name, secret values hidden
// unless revealed (masking first, then the layout makes what is shown
// terminal-safe), and the line saying where they come from.
func envFields(env *ui.Env, spec config.Spec, reveal bool, source string) []Fact {
	s := env.Styles
	if len(spec.Env) == 0 {
		return []Fact{
			{Value: "No variables set for this server", Style: s.Muted, Note: true},
			{Value: source, Style: s.Muted, Note: true, gap: true},
		}
	}
	keys := make([]string, 0, len(spec.Env))
	for k := range spec.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	fields := []Fact{{Value: "From the config; the process also gets the login shell's environment.", Style: s.Muted, Note: true}}
	hidden := false
	for i, k := range keys {
		raw := spec.Env[k]
		f := Fact{Label: k, Value: raw, Style: s.Text, Copy: raw, gap: i == 0}
		if isSecretEnv(k, raw) {
			f.secret = true
			if !reveal {
				f.Value, f.Style, hidden = secretMask, s.Muted, true
			}
		}
		if f.Copy == "" {
			// An empty value is still a value to show.
			f.Value = `""`
		}
		fields = append(fields, f)
	}
	tail := source
	if hidden {
		tail = strings.TrimPrefix(source+env.Glyphs.Separator+"secrets hidden", env.Glyphs.Separator)
	}
	return append(fields, Fact{Value: tail, Style: s.Muted, Note: true, gap: true})
}
