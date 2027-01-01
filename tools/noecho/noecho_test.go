// Package noecho_test holds the repository to one rule: a server answers a request it cannot read with no value of it. In Go every
// Connect handler is built with the options of atoom.id/common/codec; in Rust every service is made by atoom-socket, which adds its
// NoEcho interceptor. The options also say what becomes of an unknown name (record 0104): codec.CoreHandlerOptions for the key and the
// seal contract, codec.HandlerOptions for every other.
package noecho_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const codecPath = "atoom.id/common/codec"

// newHandler names what builds a Connect handler: the constructor of a generated service and those of connect-go.
var newHandler = regexp.MustCompile(`^New([A-Za-z0-9]*ServiceHandler|(Unary|ClientStream|ServerStream|BidiStream)Handler)(Simple)?$`)

// core are the packages of the generated handlers that take codec.CoreHandlerOptions: a request that was served is served (record 0079).
var core = map[string]bool{"keyv1alpha1connect": true, "sealv1alpha1connect": true}

// optionsOf names the function of package codec that gives the options of a handler whose constructor is in pkg.
func optionsOf(pkg ast.Expr) string {
	if x, ok := pkg.(*ast.Ident); ok && core[x.Name] {
		return "CoreHandlerOptions"
	}
	return "HandlerOptions"
}

// exempt are the files that build a handler without the codec, each with why.
var exempt = map[string]string{
	// The refusals of the guard: its codecs decode nothing and the body is never read (discardCodec).
	"socket/guard.go": "decodes nothing",
}

// handlers reads one Go file and returns the number of handlers it builds, and of those without their options the position and the
// options they need.
func handlers(fset *token.FileSet, f *ast.File) (built int, without []string) {
	codecName := ""
	for _, i := range f.Imports {
		if strings.Trim(i.Path.Value, `"`) == codecPath {
			codecName = "codec"
			if i.Name != nil {
				codecName = i.Name.Name
			}
		}
	}
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || !newHandler.MatchString(sel.Sel.Name) {
			return true
		}
		built++
		if want := optionsOf(sel.X); !hasOptions(call, codecName, want) {
			without = append(without, fset.Position(call.Pos()).String()+": a Connect handler without codec."+want+"(...)...")
		}
		return true
	})
	return built, without
}

// hasOptions says whether the last argument of the call is codec.<want>(...)...
func hasOptions(call *ast.CallExpr, codecName, want string) bool {
	if codecName == "" || !call.Ellipsis.IsValid() || len(call.Args) == 0 {
		return false
	}
	last, ok := call.Args[len(call.Args)-1].(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := last.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != want {
		return false
	}
	x, ok := sel.X.(*ast.Ident)
	return ok && x.Name == codecName
}

// sources calls visit with every file of the repository that ends in suffix, but for the generated code and the build directories.
func sources(t *testing.T, suffix string, visit func(rel string, src []byte)) {
	t.Helper()
	root := filepath.Join("..", "..")
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if p != root && (strings.HasPrefix(name, ".") || name == "gen" || name == "target" || name == "testdata" || name == "dist") {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, suffix) {
			return nil
		}
		src, err := os.ReadFile(p) // #nosec G304 G122 -- a file of this repository
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		visit(filepath.ToSlash(rel), src)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestEveryGoHandlerHasTheCodec(t *testing.T) {
	total := 0
	sources(t, ".go", func(rel string, src []byte) {
		if strings.HasSuffix(rel, "_test.go") || exempt[rel] != "" {
			return
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, rel, src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		built, without := handlers(fset, f)
		total += built
		for _, at := range without {
			t.Errorf("%s (%s): a request it cannot read would be quoted in its error, or an unknown name treated against record 0104", at, codecPath)
		}
	})
	// The rule that reads nothing passes: the repository has handlers.
	if total < 15 {
		t.Fatalf("only %d handlers were read: the walk or the pattern is wrong", total)
	}
}

func TestEveryRustServiceIsMadeByTheSocket(t *testing.T) {
	read := 0
	sources(t, ".rs", func(rel string, src []byte) {
		read++
		if strings.HasPrefix(rel, "socket/") || strings.Contains(rel, "/tests/") {
			return
		}
		for _, made := range []string{"ConnectRpcService::new", ".into_axum_", "connectrpc::Server::"} {
			if strings.Contains(string(src), made) {
				t.Errorf("%s: %s: serve a router with atoom-socket, or add atoom_socket::NoEcho first and last and name the file here", rel, made)
			}
		}
	})
	if read == 0 {
		t.Fatal("no Rust file was read: the walk is wrong")
	}
}

// The rule finds what it is for.
func TestTheRuleFindsAHandlerWithoutTheCodec(t *testing.T) {
	const src = `package p
import "atoom.id/common/codec"
func f() {
	a.NewItemServiceHandler(s, opts...)
	a.NewItemServiceHandler(s)
	connect.NewUnaryHandler(p, h, x)
	a.NewItemServiceHandler(s, codec.HandlerOptions(opts...)...)
	a.NewItemServiceHandler(s, codec.CoreHandlerOptions(opts...)...)
	keyv1alpha1connect.NewKeyStoreServiceHandler(s, codec.CoreHandlerOptions(opts...)...)
	keyv1alpha1connect.NewUnlockServiceHandler(s, codec.HandlerOptions(opts...)...)
	sealv1alpha1connect.NewSealServiceHandler(s, codec.HandlerOptions(opts...)...)
}`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "p.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	if built, without := handlers(fset, f); built != 8 || len(without) != 6 {
		t.Errorf("built %d, without %v", built, without)
	}
}
