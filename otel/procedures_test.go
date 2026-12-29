package otel

import (
	"os"
	"slices"
	"strings"
	"testing"
)

// testdata/procedures.txt is the list of atoom's procedures that the Rust crate reads: it is the table of procedures.go. A test of
// ports_test.go holds that table to the .proto files.
func TestTheListOfProceduresIsTheOneOfTestdata(t *testing.T) {
	lines := make([]string, 0, len(services))
	for service, methods := range services {
		lines = append(lines, service+" "+methods)
	}
	slices.Sort(lines)
	got := "# The services of atoom's contracts, one a line with their methods (procedures.go). go test -update writes this file; the\n" +
		"# Rust crate reads it.\n" + strings.Join(lines, "\n") + "\n"
	if *update {
		if err := os.WriteFile("testdata/procedures.txt", []byte(got), 0o644); err != nil { //nolint:gosec // a file of the repository
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile("testdata/procedures.txt")
	if err != nil {
		t.Fatal(err)
	}
	if string(want) != got {
		t.Errorf("testdata/procedures.txt is not the list of procedures.go:\n%s", got)
	}
}
