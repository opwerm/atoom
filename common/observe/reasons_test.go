package observe_test

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"atoom.id/common/observe"
)

type wordTable struct {
	Sides    []string
	Outcomes []string
	Reasons  []string
	Cases    []struct {
		Code   string
		Reason string
		Result string
		Word   string
	}
}

func readWords(t *testing.T) wordTable {
	t.Helper()
	raw, err := os.ReadFile("../testdata/observe.json")
	if err != nil {
		t.Fatal(err)
	}
	var tab wordTable
	if err := json.Unmarshal(raw, &tab); err != nil || len(tab.Reasons) == 0 || len(tab.Cases) == 0 {
		t.Fatalf("the table: %v", err)
	}
	return tab
}

func TestTheWordsAreThoseOfTheTable(t *testing.T) {
	tab := readWords(t)
	if got := []string{observe.Server.String(), observe.Client.String()}; !slices.Equal(got, tab.Sides) {
		t.Errorf("sides %q, want %q", got, tab.Sides)
	}
	if got := []string{observe.OK.String(), observe.Conflict.String(), observe.NotFound.String(), observe.Failed.String()}; !slices.Equal(got, tab.Outcomes) {
		t.Errorf("outcomes %q, want %q", got, tab.Outcomes)
	}
	if !slices.IsSorted(tab.Reasons) || len(slices.Compact(slices.Clone(tab.Reasons))) != len(tab.Reasons) || slices.Contains(tab.Reasons, "other") {
		t.Error("the reasons of the table are not sorted, hold a word twice or hold the word other")
	}
	if got := observe.Reasons(); !slices.Equal(got, tab.Reasons) {
		t.Errorf("the reasons of the package are not those of the table:\n%q\n%q", got, tab.Reasons)
	}
	for _, c := range tab.Cases {
		got := observe.Classify(c.Code, c.Reason)
		want := observe.Outcome{Result: got.Result, Code: c.Code, Reason: c.Word}
		if got != want || got.Result.String() != c.Result {
			t.Errorf("%q %q: %+v (%s), want %s with the word %q", c.Code, c.Reason, got, got.Result, c.Result, c.Word)
		}
	}
}

var (
	reasonShape = regexp.MustCompile(`^[a-z][a-z_]*$`)
	reasonConst = regexp.MustCompile(`^[Rr]eason([A-Z0-9_]|$)`)
	// Rust: a constant, a refusal made with a code and a word, a field, and the local helper that takes a word and a path.
	rustWords = regexp.MustCompile(`(?:REASON_[A-Z_]+\s*:\s*&(?:'static\s+)?str\s*=|ErrorCode::\w+\s*,|\breason\s*:|\binvalid\()\s*"([a-z][a-z_]*)"`)
	// A row of a table of a contract: in the comment of a proto file, and in a page.
	protoRow = regexp.MustCompile(`^//\s{1,4}([a-z][a-z_]*)\s+[a-z_]+\s`)
	pageRow  = regexp.MustCompile("^\\| `(?:canceled|unknown|invalid_argument|deadline_exceeded|not_found|already_exists|permission_denied|resource_exhausted|failed_precondition|aborted|out_of_range|unimplemented|internal|unavailable|data_loss|unauthenticated)` \\| `([a-z][a-z_]*)` \\|")
)

// Every reason word that the sources of the repository name is in the list: a constant of a port whose name starts with "reason", a
// literal that a function gets as its reason, a row of a contract's table, and the same in Rust. A word that is missing would reach an
// observer as "other".
func TestEveryReasonOfTheRepositoryIsInTheList(t *testing.T) {
	root := filepath.Join("..", "..")
	if _, err := os.Stat(filepath.Join(root, "go.work")); err != nil {
		t.Skip("this module is not in its repository")
	}
	found := map[string]string{} // word -> one file that names it
	add := func(word, file string) {
		if reasonShape.MatchString(word) && word != "other" {
			found[word] = file
		}
	}
	var files []*ast.File
	var names []string
	fset := token.NewFileSet()
	repository := os.DirFS(root)
	err := fs.WalkDir(repository, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			// Test code, generated code and what is built are not contracts; a directory whose name ends in "test" is test support.
			if path != "." && (strings.HasPrefix(name, ".") || strings.HasSuffix(name, "test") || slices.Contains([]string{"gen", "target", "testdata", "tests", "node_modules"}, name)) {
				return filepath.SkipDir
			}
			// Its reasons are those of a file: the library gives them to the host that called it, and no contract carries them.
			if path == "blocks/seal/wrapsfile" {
				return filepath.SkipDir
			}
			return nil
		}
		ext := filepath.Ext(name)
		switch {
		case strings.HasSuffix(name, "_test.go"), strings.HasSuffix(name, "_tests.rs"):
			return nil
		case ext != ".go" && ext != ".rs" && ext != ".proto" && ext != ".md":
			return nil
		}
		raw, err := fs.ReadFile(repository, path)
		if err != nil {
			return err
		}
		switch ext {
		case ".go":
			f, err := parser.ParseFile(fset, path, raw, 0)
			if err != nil {
				return err
			}
			files, names = append(files, f), append(names, path)
		case ".rs":
			source, _, _ := strings.Cut(string(raw), "#[cfg(test)]\nmod ")
			for _, m := range rustWords.FindAllStringSubmatch(source, -1) {
				add(m[1], path)
			}
		case ".proto":
			table := false
			for line := range strings.Lines(string(raw)) {
				switch fields := strings.Fields(line); {
				case len(fields) > 2 && fields[0] == "//" && fields[1] == "reason" && fields[2] == "code":
					table = true
				case len(fields) < 2:
					table = false
				case table:
					if m := protoRow.FindStringSubmatch(line); m != nil {
						add(m[1], path)
					}
				}
			}
		case ".md":
			for line := range strings.Lines(string(raw)) {
				if m := pageRow.FindStringSubmatch(line); m != nil {
					add(m[1], path)
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// The helpers: an exported one is known by its package's name, another one in its own directory.
	helpers := map[string]int{"refusal.New": 1}
	key := func(dir, pkg, name string) string {
		if ast.IsExported(name) {
			return pkg + "." + name
		}
		return dir + " " + name
	}
	for i, f := range files {
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			at := 0
			for _, field := range fn.Type.Params.List {
				for _, p := range field.Names {
					if p.Name == "reason" {
						helpers[key(filepath.Dir(names[i]), f.Name.Name, fn.Name.Name)] = at
					}
					at++
				}
			}
		}
	}
	for i, f := range files {
		file, dir := names[i], filepath.Dir(names[i])
		literal := func(e ast.Expr) {
			if l, ok := e.(*ast.BasicLit); ok && l.Kind == token.STRING {
				if s, err := strconv.Unquote(l.Value); err == nil {
					add(s, file)
				}
			}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.ValueSpec:
				for j, name := range n.Names {
					if reasonConst.MatchString(name.Name) && j < len(n.Values) {
						literal(n.Values[j])
					}
				}
			case *ast.KeyValueExpr:
				if k, ok := n.Key.(*ast.Ident); ok && k.Name == "Reason" {
					literal(n.Value)
				}
			case *ast.CallExpr:
				var name string
				pkg := f.Name.Name
				switch fun := n.Fun.(type) {
				case *ast.Ident:
					name = fun.Name
				case *ast.SelectorExpr:
					name = fun.Sel.Name
					if x, ok := fun.X.(*ast.Ident); ok {
						pkg = x.Name
					}
				}
				if at, ok := helpers[key(dir, pkg, name)]; ok && at < len(n.Args) {
					literal(n.Args[at])
				}
			}
			return true
		})
	}

	list := readWords(t).Reasons
	for _, w := range slices.Sorted(maps.Keys(found)) {
		if !slices.Contains(list, w) {
			t.Errorf("the reason %q (%s) is not in common/testdata/observe.json and common/observe/reasons.go", w, found[w])
		}
	}
	// The scan itself: a word of each way of naming one.
	for _, w := range []string{"version", "absent", "pin_blocked", "idempotency_key", "declined", "unsupported"} {
		if found[w] == "" {
			t.Errorf("the scan did not find %q: it reads too little", w)
		}
	}
}
