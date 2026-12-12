package main

import (
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// corePure lists what a pure core may import: it reads no clock, starts no
// goroutine and touches nothing of the operating system, so every decision
// it makes is a pure function of its state and events.
var corePure = map[string]bool{"cmp": true, "maps": true, "slices": true, "sort": true, "strconv": true, "strings": true}

// pureCores are the packages held to corePure: the shim's core, the
// daemon's run view and the loop that owns them. One may import another.
var pureCores = []string{"/internal/shim/core", "/internal/supervisor/runview", "/internal/supervisor/loop"}

func isPureCore(path string) bool {
	return slices.ContainsFunc(pureCores, func(s string) bool { return strings.HasSuffix(path, s) })
}

// coreImports reports an import of a pure core outside corePure and the
// other pure cores. Their tests and explorers may import what they need.
var coreImports = &analysis.Analyzer{
	Name: "coreimports",
	Doc:  "reports imports of a pure core other than cmp, maps, slices, sort, strconv, strings and the other pure cores",
	Run: func(pass *analysis.Pass) (any, error) {
		if !isPureCore(pass.Pkg.Path()) {
			return nil, nil
		}
		for _, f := range pass.Files {
			if strings.HasSuffix(filepath.Base(pass.Fset.File(f.Pos()).Name()), "_test.go") {
				continue
			}
			for _, spec := range f.Imports {
				path, err := strconv.Unquote(spec.Path.Value)
				if err == nil && !corePure[path] && !isPureCore(path) {
					pass.Reportf(spec.Pos(), "%s stays pure: it may import only cmp, maps, slices, sort, strconv, strings and the other pure cores, not %s", pass.Pkg.Name(), path)
				}
			}
		}
		return nil, nil
	},
}
