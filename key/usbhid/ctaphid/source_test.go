package ctaphid

import (
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The command bytes that exist are read from the source: a new one has to be added here on purpose. newFrame is the only way a
// frame is made, and request the only way a request goes out.
func TestCommandBytes(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	var frames, requests []string
	set := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(set, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch v := n.(type) {
			case *ast.ValueSpec:
				for i, id := range v.Names {
					typ := ""
					if v.Type != nil {
						typ = types.ExprString(v.Type)
					}
					if !strings.HasPrefix(id.Name, "hid") && typ != "Command" {
						continue
					}
					lit, ok := v.Values[i].(*ast.BasicLit)
					if !ok {
						t.Fatalf("%s is not a number in the source", id.Name)
					}
					x, err := strconv.ParseInt(lit.Value, 0, 16)
					if err != nil {
						t.Fatal(err)
					}
					got[id.Name] = x
				}
			case *ast.CallExpr:
				switch fn := types.ExprString(v.Fun); fn {
				case "newFrame":
					frames = append(frames, types.ExprString(v.Args[1]))
				case "k.request":
					var arg strings.Builder
					if err := format.Node(&arg, set, v.Args[2]); err != nil {
						t.Fatal(err)
					}
					requests = append(requests, types.ExprString(v.Args[1])+" "+arg.String())
				}
			}
			return true
		})
	}
	want := map[string]int64{
		// CTAPHID: sent are INIT, CBOR, CANCEL and the read of the device information; received also KEEPALIVE and ERROR.
		"hidInit": 0x06, "hidCBOR": 0x10, "hidCancel": 0x11, "hidKeepalive": 0x3B, "hidError": 0x3F, "hidDeviceInfo": 0x42,
		// CTAP2 inside CBOR.
		"CommandInfo": 0x04, "CommandSelection": 0x0B,
	}
	if !maps.Equal(got, want) {
		t.Errorf("command bytes in the source: %v", got)
	}
	// The vendor command next to the one Serial sends writes to the key. It is never to be here.
	for name, x := range got {
		if x == 0x43 {
			t.Errorf("%s is 0x43", name)
		}
	}
	slices.Sort(frames)
	if w := []string{"cmd", "hidCancel", "hidInit"}; !slices.Equal(frames, w) {
		t.Errorf("frames are made for %v, want %v", frames, w)
	}
	slices.Sort(requests)
	if w := []string{"hidCBOR []byte{byte(c)}", "hidDeviceInfo []byte{0}"}; !slices.Equal(requests, w) {
		t.Errorf("requests are %v, want %v", requests, w)
	}
}
