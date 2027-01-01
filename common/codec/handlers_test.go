package codec_test

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The handlers of the contracts that do not break (record 0079) take CoreHandlerOptions; every other one takes HandlerOptions.
var coreContracts = []string{"keyv1alpha1connect", "sealv1alpha1connect"}

var (
	generatedHandler = regexp.MustCompile(`^New\w+ServiceHandler$`)
	connectHandler   = regexp.MustCompile(`^New(Unary|ClientStream|ServerStream|BidiStream)Handler(Simple)?$`)
)

// Every Connect handler that the repository makes has the rule of unknown names, so that a new one cannot forget it: the last
// argument of its constructor is codec.HandlerOptions(...)..., or codec.CoreHandlerOptions(...)... for a contract of record 0079.
func TestEveryHandlerOfTheRepositoryHasTheRule(t *testing.T) {
	root := filepath.Join("..", "..")
	if _, err := os.Stat(filepath.Join(root, "go.work")); err != nil {
		t.Skip("this module is not in its repository")
	}
	// The handlers of the socket's guard answer a refused caller, and read nothing.
	own := []string{"socket/guard.go"}
	fset := token.NewFileSet()
	repository := os.DirFS(root)
	made := 0
	err := fs.WalkDir(repository, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if path != "." && (strings.HasPrefix(name, ".") || slices.Contains([]string{"gen", "target", "testdata", "node_modules"}, name)) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || slices.Contains(own, path) {
			return nil
		}
		raw, err := fs.ReadFile(repository, path)
		if err != nil {
			return err
		}
		f, err := parser.ParseFile(fset, path, raw, 0)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			fun := call.Fun
			if indexed, ok := fun.(*ast.IndexListExpr); ok {
				fun = indexed.X
			}
			selector, ok := fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, ok := selector.X.(*ast.Ident)
			if !ok {
				return true
			}
			generated := strings.HasSuffix(pkg.Name, "connect") && pkg.Name != "connect" && generatedHandler.MatchString(selector.Sel.Name)
			byHand := pkg.Name == "connect" && connectHandler.MatchString(selector.Sel.Name)
			if !generated && !byHand {
				return true
			}
			made++
			want := "codec.HandlerOptions("
			if slices.Contains(coreContracts, pkg.Name) {
				want = "codec.CoreHandlerOptions("
			}
			var last bytes.Buffer
			if err := printer.Fprint(&last, fset, call.Args[len(call.Args)-1]); err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(last.String(), want) || !call.Ellipsis.IsValid() {
				t.Errorf("%s: %s.%s takes %s, want %s...)...", fset.Position(call.Pos()), pkg.Name, selector.Sel.Name, last.String(), want)
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if made < 30 {
		t.Errorf("the scan found %d handlers: it reads too little", made)
	}
}
