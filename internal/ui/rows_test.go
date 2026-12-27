package ui

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
)

// Rows show text the app does not control: report titles, unit names, warnings. Adwaita
// parses row text as Pango markup unless told not to, and text it cannot parse, such as
// "Wi-Fi & Bluetooth", is not shown at all. Widgets need a display, so this checks the
// source: only newActionRow creates action rows, and it turns markup off.
func TestActionRowsShowPlainText(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	plain := false
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			inHelper := ok && fn.Name.Name == "newActionRow"
			ast.Inspect(decl, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.SelectorExpr:
					if pkg, ok := n.X.(*ast.Ident); ok && pkg.Name == "adw" && n.Sel.Name == "NewActionRow" && !inHelper {
						t.Errorf("%s: use newActionRow, which shows text as written", fset.Position(n.Pos()))
					}
				case *ast.CallExpr:
					sel, ok := n.Fun.(*ast.SelectorExpr)
					if !ok || !inHelper || sel.Sel.Name != "SetUseMarkup" || len(n.Args) != 1 {
						return true
					}
					if arg, ok := n.Args[0].(*ast.Ident); ok && arg.Name == "false" {
						plain = true
					}
				}
				return true
			})
		}
	}
	if !plain {
		t.Error("newActionRow must call SetUseMarkup(false)")
	}
}
