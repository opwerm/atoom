package search_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"atoom.id/search"
	searchv1alpha1 "atoom.id/search/gen/atoom/search/v1alpha1"
)

func TestDeclarations(t *testing.T) {
	for _, kind := range []string{"good", "bad"} {
		files, err := filepath.Glob("testdata/declarations/" + kind + "/*.json")
		if err != nil || len(files) == 0 {
			t.Fatalf("no vectors of %s: %v", kind, err)
		}
		for _, f := range files {
			b, err := os.ReadFile(f) //nolint:gosec // the test's own files
			if err != nil {
				t.Fatal(err)
			}
			if _, err = search.ParseDeclaration(b); (err == nil) != (kind == "good") {
				t.Errorf("%s: %v", f, err)
			} else if err != nil && !errors.Is(err, search.ErrDeclaration) {
				t.Errorf("%s: not an ErrDeclaration: %v", f, err)
			}
		}
	}
	if _, err := search.NewSchema(nil); err == nil {
		t.Error("no declaration is accepted")
	}
	many := &searchv1alpha1.Declaration{Languages: []string{"en"}}
	for i := range search.MaxFields + 1 {
		many.Fields = append(many.Fields, &searchv1alpha1.FieldDeclaration{Name: fmt.Sprint("f", i), Type: searchv1alpha1.FieldType_FIELD_TYPE_INT})
	}
	if _, err := search.NewSchema(many); err == nil {
		t.Error("33 fields are accepted")
	}
}

func TestTheOrderOfADeclarationDoesNotCount(t *testing.T) {
	b, err := os.ReadFile("testdata/declarations/good/full.json")
	if err != nil {
		t.Fatal(err)
	}
	a, err := search.ParseDeclaration(b)
	if err != nil {
		t.Fatal(err)
	}
	other := &searchv1alpha1.Declaration{Languages: a.Languages(), ExactParts: []string{"To: name", "from"}}
	for _, f := range a.Fields() {
		f = proto.CloneOf(f)
		slices.Reverse(f.Members)
		other.Fields = append(other.Fields, f)
	}
	slices.Reverse(other.Fields)
	slices.Reverse(other.Languages)
	c, err := search.NewSchema(other)
	if err != nil {
		t.Fatal(err)
	}
	if a.Canonical() != c.Canonical() {
		t.Errorf("%s\n--\n%s", a.Canonical(), c.Canonical())
	}
	other.Fields[0].Facet = !other.Fields[0].GetFacet()
	other.Fields[0].Type, other.Fields[0].Members = searchv1alpha1.FieldType_FIELD_TYPE_TEXT, nil
	if c, err = search.NewSchema(other); err != nil {
		t.Fatal(err)
	}
	if a.Canonical() == c.Canonical() {
		t.Error("another declaration has the same text")
	}
	// A schema is not changed through the declaration it was made of.
	if other.Languages[0] = "xx"; strings.Contains(c.Canonical(), "language xx") {
		t.Error("the schema holds the caller's message")
	}
}
