// Package lint holds source checks that run with `go test ./...` (and so with
// `make test`). Each check encodes a mistake that was found and fixed once, so
// it cannot come back unnoticed.
package lint

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

type file struct {
	path string
	ast  *ast.File
	fset *token.FileSet
}

// sources parses every non-test .go file in the bench module.
func sources(t *testing.T) []file {
	t.Helper()
	root := filepath.Join("..", "..")
	fset := token.NewFileSet()
	var out []file
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, p, nil, parser.ParseComments)
		if err != nil {
			return err
		}
		out = append(out, file{path: p, ast: f, fset: fset})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) == 0 {
		t.Fatal("found no Go sources; the walk root is wrong")
	}
	return out
}

func (f file) pos(n ast.Node) string {
	p := f.fset.Position(n.Pos())
	rel, _ := filepath.Rel(filepath.Join("..", ".."), p.Filename) // only shortens the message
	return rel + ":" + strconv.Itoa(p.Line)
}

// A blank identifier in the last position on the left of a call discards its
// error. The runner once dropped results.jsonl rows this way, which silently
// changed the leaderboard's denominators. A discard is allowed only with a
// comment on the same line that says why the result cannot matter.
func TestNoUnexplainedDiscards(t *testing.T) {
	for _, f := range sources(t) {
		commented := map[int]bool{}
		for _, cg := range f.ast.Comments {
			commented[f.fset.Position(cg.Pos()).Line] = true
		}
		ast.Inspect(f.ast, func(n ast.Node) bool {
			as, ok := n.(*ast.AssignStmt)
			if !ok || len(as.Rhs) != 1 {
				return true
			}
			if _, isCall := as.Rhs[0].(*ast.CallExpr); !isCall {
				return true
			}
			// Go returns the error last, so `_, err = f()` keeps it and passes.
			last, ok := as.Lhs[len(as.Lhs)-1].(*ast.Ident)
			if ok && last.Name == "_" && !commented[f.fset.Position(as.Pos()).Line] {
				t.Errorf("%s: a call's last result (by convention its error) is discarded with _ and no comment. "+
					"Handle the error, or add a same-line comment saying why it cannot matter.", f.pos(as))
			}
			return true
		})
	}
}

// An error branch that only prints lets the program carry on as if the call
// had worked. The runner once logged a failed revert this way and scored the
// next scenario on a cluster that still held the fault. Return the error,
// record it, or add a same-line comment on the if saying why carrying on is safe.
func TestNoErrorBranchThatOnlyPrints(t *testing.T) {
	printers := map[string]bool{"logf": true, "Printf": true, "Println": true, "Print": true, "Fprintf": true, "Fprintln": true, "Fprint": true}
	for _, f := range sources(t) {
		commented := map[int]bool{}
		for _, cg := range f.ast.Comments {
			commented[f.fset.Position(cg.Pos()).Line] = true
		}
		ast.Inspect(f.ast, func(n ast.Node) bool {
			is, ok := n.(*ast.IfStmt)
			if !ok || !isErrCheck(is.Cond) || len(is.Body.List) == 0 || commented[f.fset.Position(is.Pos()).Line] {
				return true
			}
			for _, st := range is.Body.List {
				es, ok := st.(*ast.ExprStmt)
				if !ok {
					return true
				}
				call, ok := es.X.(*ast.CallExpr)
				if !ok || !printers[calleeName(call)] {
					return true
				}
			}
			t.Errorf("%s: this error branch only prints, so the caller carries on as if the call worked. "+
				"Return or record the error, or add a same-line comment on the if saying why carrying on is safe.", f.pos(is))
			return true
		})
	}
}

// isErrCheck matches `x != nil` where x is an identifier ending in err or Err.
func isErrCheck(e ast.Expr) bool {
	b, ok := e.(*ast.BinaryExpr)
	if !ok || b.Op != token.NEQ {
		return false
	}
	id, ok := b.X.(*ast.Ident)
	nilID, isNil := b.Y.(*ast.Ident)
	return ok && isNil && nilID.Name == "nil" && (strings.HasSuffix(id.Name, "err") || strings.HasSuffix(id.Name, "Err"))
}

func calleeName(c *ast.CallExpr) string {
	switch fn := c.Fun.(type) {
	case *ast.Ident:
		return fn.Name
	case *ast.SelectorExpr:
		return fn.Sel.Name
	}
	return ""
}

// Comparing against a string literal that equals a declared constant forks
// the vocabulary: renaming the constant leaves the literal behind, and the
// comparison quietly stops matching. report.go once compared Status with "ok"
// and Category with "no_fault" this way. Use the constant.
func TestNoLiteralsShadowingConstants(t *testing.T) {
	files := sources(t)
	consts := map[string]string{} // literal value -> constant name
	for _, f := range files {
		for _, d := range f.ast.Decls {
			g, ok := d.(*ast.GenDecl)
			if !ok || g.Tok != token.CONST {
				continue
			}
			for _, spec := range g.Specs {
				vs := spec.(*ast.ValueSpec)
				for i, v := range vs.Values {
					if s, ok := stringLit(v); ok && s != "" && i < len(vs.Names) {
						consts[s] = f.ast.Name.Name + "." + vs.Names[i].Name
					}
				}
			}
		}
	}
	for _, f := range files {
		check := func(e ast.Expr) {
			if s, ok := stringLit(e); ok {
				if name, dup := consts[s]; dup {
					t.Errorf("%s: compares with the literal %q, which is the value of %s. Use the constant.", f.pos(e), s, name)
				}
			}
		}
		ast.Inspect(f.ast, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.BinaryExpr:
				if n.Op == token.EQL || n.Op == token.NEQ {
					check(n.X)
					check(n.Y)
				}
			case *ast.CaseClause:
				for _, e := range n.List {
					check(e)
				}
			}
			return true
		})
	}
}

func stringLit(e ast.Expr) (string, bool) {
	bl, ok := e.(*ast.BasicLit)
	if !ok || bl.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(bl.Value)
	return s, err == nil
}
