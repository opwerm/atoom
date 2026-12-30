package lockedfile

import (
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// Only a program that imports this package links age (record 0102): no other package of the module does.
func TestOnlyThisPackageLinksAge(t *testing.T) {
	list := func(args ...string) []string {
		t.Helper()
		out, err := exec.Command("go", append([]string{"list"}, args...)...).Output() //nolint:gosec // fixed arguments
		if err != nil {
			t.Fatalf("go list %v: %v", args, err)
		}
		return strings.Fields(string(out))
	}
	const own = "atoom.id/key/software/lockedfile"
	packages := list("atoom.id/key/software/...")
	if !slices.Contains(packages, own) || len(packages) < 4 {
		t.Fatalf("the packages of the module: %v", packages)
	}
	for _, p := range packages {
		links := slices.Contains(list("-deps", p), "filippo.io/age")
		if links != (p == own) {
			t.Errorf("%s links age: %v", p, links)
		}
	}
}
