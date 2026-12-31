package secretfile_test

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"atoom.id/common/secretfile"
)

// The cases that the Rust twin reads too (common/src/secretfile.rs).
func TestSharedRule(t *testing.T) {
	raw, err := os.ReadFile("../testdata/secretfile.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Cases []struct {
			Name, Content, Want, Refused string
			Repeat                       int
		}
	}
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc.Cases) == 0 {
		t.Fatalf("the cases: %v", err)
	}
	for _, c := range doc.Cases {
		n := max(c.Repeat, 1)
		content, want := strings.Repeat(c.Content, n), strings.Repeat(c.Want, n)
		got, err := secretfile.Secret(file(t, content))
		refused := ""
		switch {
		case errors.Is(err, secretfile.ErrEmpty):
			refused = "empty"
		case err != nil && strings.Contains(err.Error(), "more than one line end, a carriage return alone, or a zero byte"):
			refused = "not_one_line"
		case err != nil && strings.Contains(err.Error(), "larger than"):
			refused = "large"
		case err != nil:
			refused = err.Error()
		}
		if refused != c.Refused || (c.Refused == "" && got != want) || (c.Refused != "" && got != "") {
			t.Errorf("%s: refused %q, want %q; %d bytes of secret", c.Name, refused, c.Refused, len(got))
		}
	}
}
