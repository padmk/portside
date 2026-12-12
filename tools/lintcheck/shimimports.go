package main

import (
	"slices"
	"strconv"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// shimPkg is the shim's code; its subpackages are held to the same list.
const shimPkg = "/internal/shim"

// shimAllowed is what the shim may import beside the standard library
// and its own subpackages (design v3, section 9): it runs for the whole
// life of a server, so it stays small and depends on nothing of the
// daemon. Entries that begin with "/" are packages of this module.
var shimAllowed = []string{
	"golang.org/x/sys/unix",
	"github.com/creack/pty",
	"/internal/app",
	groupPkg,
}

func isShimPkg(path string) bool {
	i := strings.Index(path, shimPkg)
	return i >= 0 && (len(path) == i+len(shimPkg) || path[i+len(shimPkg)] == '/')
}

// shimMayImport reports whether the shim package pkg may import path.
func shimMayImport(pkg, path string) bool {
	module := pkg[:strings.Index(pkg, shimPkg)]
	if own, ok := strings.CutPrefix(path, module+"/"); ok {
		return isShimPkg(path) || slices.Contains(shimAllowed, "/"+own)
	}
	if first, _, _ := strings.Cut(path, "/"); !strings.Contains(first, ".") {
		return true // the standard library
	}
	return slices.Contains(shimAllowed, path)
}

// shimImports reports an import of the shim outside its allow-list. Its
// tests, and the explorer that checks its model, may import what they
// need.
var shimImports = &analysis.Analyzer{
	Name: "shimimports",
	Doc:  "reports imports of internal/shim beyond the standard library, x/sys/unix, the PTY package, internal/app, internal/procgroup and its own subpackages",
	Run: func(pass *analysis.Pass) (any, error) {
		if !isShimPkg(pass.Pkg.Path()) || strings.HasSuffix(pass.Pkg.Path(), shimPkg+"/explore") {
			return nil, nil
		}
		for _, f := range pass.Files {
			if isTestFile(pass, f.Pos()) {
				continue
			}
			for _, spec := range f.Imports {
				path, err := strconv.Unquote(spec.Path.Value)
				if err == nil && !shimMayImport(pass.Pkg.Path(), path) {
					pass.Reportf(spec.Pos(), "the shim may import only the standard library, x/sys/unix, the PTY package, internal/app, internal/procgroup and its own subpackages, not %s", path)
				}
			}
		}
		return nil, nil
	},
}
