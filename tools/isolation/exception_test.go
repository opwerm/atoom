package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTheExceptionIsForOneLibraryAndOneBlock(t *testing.T) {
	s := shared{"key/sealed": true}
	blocks := []lib{goLib("blocks/seal", []string{"key"}, nil), goLib("blocks/token", []string{"key"}, nil), goLib("key", nil, nil)}
	for _, c := range []struct {
		l    lib
		want string // "" for no problem
	}{
		{goLib("key/sealed", []string{"key", "blocks/seal"}, nil), ""},
		{goLib("key/service", []string{"key", "blocks/seal"}, nil), ""},
		{goLib("key/service", []string{"blocks/token"}, nil), "requires blocks/token"},
		{goLib("key/sealed", []string{"blocks/token"}, nil), "requires blocks/token"},
		{goLib("key/software", []string{"key", "blocks/seal"}, nil), "requires blocks/seal"},
	} {
		got := strings.Join(checkAll(append(blocks[:3:3], c.l), s), "\n")
		if (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s requiring %v: %q, want %q", c.l.Dir, c.l.Atoom, got, c.want)
		}
	}
}

func TestTheExceptionIsForTheGeneratedCodeAlone(t *testing.T) {
	root := t.TempDir()
	write := func(name, imports string) {
		p := filepath.Join(root, "key", "sealed", name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("package sealed\n\nimport (\n"+imports+")\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	exceptions := map[string]string{"key/sealed": "blocks/seal"}
	write("good.go", "\t_ \"atoom.id/blocks/seal/gen/atoom/seal/v1alpha1\"\n\t_ \"atoom.id/blocks/sealer\"\n")
	if got, err := checkClientExceptions(root, exceptions); err != nil || len(got) != 0 {
		t.Fatalf("generated code: %v, %v", got, err)
	}
	write("bad.go", "\t_ \"atoom.id/blocks/seal\"\n")
	write("sub/bad_test.go", "\t_ \"atoom.id/blocks/seal/conformance\"\n")
	got, err := checkClientExceptions(root, exceptions)
	if err != nil {
		t.Fatal(err)
	}
	all := strings.Join(got, "\n")
	if len(got) != 2 || !strings.Contains(all, "key/sealed/bad.go: imports atoom.id/blocks/seal:") || !strings.Contains(all, "key/sealed/sub/bad_test.go: imports atoom.id/blocks/seal/conformance:") {
		t.Fatalf("the block's code: %q", got)
	}
}
