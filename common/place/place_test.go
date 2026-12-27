package place_test

import (
	"encoding/json"
	"os"
	"slices"
	"testing"

	"atoom.id/common/place"
)

type table struct {
	Places []struct {
		Name    string
		Program string
		Set     []string
		Place   string
	}
	Args []struct {
		Value string
		Args  []string
		Error bool
	}
}

func readTable(t *testing.T) table {
	t.Helper()
	raw, err := os.ReadFile("../testdata/place.json")
	if err != nil {
		t.Fatal(err)
	}
	var tab table
	if err := json.Unmarshal(raw, &tab); err != nil || len(tab.Places) == 0 || len(tab.Args) == 0 {
		t.Fatalf("the table: %v", err)
	}
	return tab
}

func TestPlaces(t *testing.T) {
	for _, c := range readTable(t).Places {
		got := place.From(c.Program, func(k string) string {
			if slices.Contains(c.Set, k) {
				return "x"
			}
			return ""
		})
		if got.String() != c.Place || got.Lambda() != (c.Place != "elsewhere") {
			t.Errorf("%s: %s, want %s", c.Name, got, c.Place)
		}
	}
}

func TestParseArgs(t *testing.T) {
	for _, c := range readTable(t).Args {
		got, err := place.ParseArgs("X_ARGS", c.Value)
		if (err != nil) != c.Error || !slices.Equal(got, c.Args) {
			t.Errorf("%q: %q, %v", c.Value, got, err)
		}
	}
}

func TestArgs(t *testing.T) {
	for _, c := range []struct {
		name, api string
		argv      []string
		want      []string
	}{
		{"arguments win on Lambda", "127.0.0.1:1", []string{"p", "version"}, []string{"version"}},
		{"Lambda gives none", "127.0.0.1:1", []string{"p"}, []string{"serve"}},
		{"elsewhere the variable is not read", "", []string{"p"}, nil},
		{"no name at all", "", nil, nil},
	} {
		t.Setenv(place.RuntimeAPIEnv, c.api)
		t.Setenv("X_ARGS", `["serve"]`)
		if got, err := place.Args(c.argv, "X_ARGS"); err != nil || !slices.Equal(got, c.want) {
			t.Errorf("%s: %q, %v", c.name, got, err)
		}
	}
	t.Setenv(place.RuntimeAPIEnv, "127.0.0.1:1")
	t.Setenv("X_ARGS", "serve")
	if _, err := place.Args([]string{"p"}, "X_ARGS"); err == nil {
		t.Error("a value that is no array was taken")
	}
}
