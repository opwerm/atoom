package start_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A program may import the package before it locks its memory: it links no telemetry SDK, it has no init, and no variable of it calls
// anything but errors.New.
func TestImportDoesNothing(t *testing.T) {
	linked, err := exec.CommandContext(t.Context(), "go", "list", "-deps", ".").Output()
	if err != nil {
		t.Fatal(err)
	}
	for name := range strings.Lines(string(linked)) {
		if strings.HasPrefix(name, "go.opentelemetry.io/") || strings.HasPrefix(name, "github.com/prometheus/") {
			t.Errorf("links %s", name)
		}
	}

	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("the sources: %v", err)
	}
	set := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(set, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range file.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				if d.Recv == nil && d.Name.Name == "init" {
					t.Errorf("%s has an init", name)
				}
			case *ast.GenDecl:
				if d.Tok != token.VAR {
					continue
				}
				ast.Inspect(d, func(n ast.Node) bool {
					if call, ok := n.(*ast.CallExpr); ok {
						if f, ok := call.Fun.(*ast.SelectorExpr); !ok || f.Sel.Name != "New" {
							t.Errorf("%s: a variable calls something at %s", name, set.Position(call.Pos()))
						}
					}
					return true
				})
			}
		}
	}
}
