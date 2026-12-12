package main

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ast/inspector"
)

// groupPkg is the package whose Signal is the one function that signals a
// process group, and whose Child is the group of an unreaped child.
const groupPkg = "/internal/procgroup"

// groupSignal reports a kill with a negative pid anywhere but in
// procgroup.Signal, and a procgroup.Child built anywhere but in
// procgroup.Of, which takes the *os.Process of a started child. A group
// id is safe to signal only while its leader is an unreaped child of the
// caller, so every group signal goes through that one typed function.
// Tests are exempt: they check the identities they signal themselves.
var groupSignal = &analysis.Analyzer{
	Name:     "groupsignal",
	Doc:      "reports group kills (negative pid) outside procgroup.Signal and procgroup.Child values built outside procgroup.Of",
	Requires: []*analysis.Analyzer{inspect.Analyzer},
	Run: func(pass *analysis.Pass) (any, error) {
		ins := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector)
		inGroupPkg := strings.HasSuffix(pass.Pkg.Path(), groupPkg)
		ins.WithStack([]ast.Node{(*ast.CallExpr)(nil), (*ast.CompositeLit)(nil)}, func(n ast.Node, push bool, stack []ast.Node) bool {
			if !push || isTestFile(pass, n.Pos()) {
				return true
			}
			fn := enclosingFunc(stack)
			switch n := n.(type) {
			case *ast.CallExpr:
				if isKill(pass, n) && len(n.Args) == 2 && negative(pass, n.Args[0]) && !(inGroupPkg && fn == "Signal") {
					pass.Reportf(n.Pos(), "a kill with a negative pid signals a process group: use procgroup.Signal with the procgroup.Child of an unreaped child")
				}
			case *ast.CompositeLit:
				if isGroupChild(pass.TypesInfo.TypeOf(n)) && !(inGroupPkg && fn == "Of") {
					pass.Reportf(n.Pos(), "procgroup.Child is built only by procgroup.Of from a started, unreaped child")
				}
			}
			return true
		})
		return nil, nil
	},
}

func isTestFile(pass *analysis.Pass, pos token.Pos) bool {
	return strings.HasSuffix(pass.Fset.File(pos).Name(), "_test.go")
}

// enclosingFunc is the name of the function declaration around the
// innermost node of stack, "" at package level.
func enclosingFunc(stack []ast.Node) string {
	for i := len(stack) - 1; i >= 0; i-- {
		if d, ok := stack[i].(*ast.FuncDecl); ok {
			return d.Name.Name
		}
	}
	return ""
}

// isKill reports a call of syscall.Kill or unix.Kill.
func isKill(pass *analysis.Pass, call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Kill" {
		return false
	}
	fn, ok := pass.TypesInfo.Uses[sel.Sel].(*types.Func)
	if !ok || fn.Pkg() == nil {
		return false
	}
	switch fn.Pkg().Path() {
	case "syscall", "golang.org/x/sys/unix":
		return true
	}
	return false
}

// negative reports a pid argument written as a negation or a negative
// constant.
func negative(pass *analysis.Pass, e ast.Expr) bool {
	if u, ok := ast.Unparen(e).(*ast.UnaryExpr); ok && u.Op == token.SUB {
		return true
	}
	if tv, ok := pass.TypesInfo.Types[e]; ok && tv.Value != nil && tv.Value.Kind() == constant.Int {
		return constant.Sign(tv.Value) < 0
	}
	return false
}

func isGroupChild(t types.Type) bool {
	named, ok := types.Unalias(t).(*types.Named)
	if !ok {
		return false
	}
	obj := named.Obj()
	return obj.Pkg() != nil && strings.HasSuffix(obj.Pkg().Path(), groupPkg) && obj.Name() == "Child"
}
