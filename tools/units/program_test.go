package units

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A start of the program's template unit that always fails ends as failed, and a refused configuration is not tried again. What this
// does under a systemd is tools/scripts/systemd-atoom-aws.sh.
func TestTheProgramUnitStopsAStartThatAlwaysFails(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(root, programUnit))
	if err != nil {
		t.Fatal(err)
	}
	unit, _, _ := strings.Cut(string(b), "[Service]")
	lines := strings.Split(string(b), "\n")
	for _, want := range []string{"StartLimitIntervalSec=1200", "StartLimitBurst=10"} {
		if !slices.Contains(strings.Split(unit, "\n"), want) {
			t.Errorf("%s has no line %q in [Unit]", programUnit, want)
		}
	}
	if !slices.Contains(lines, "RestartPreventExitStatus=2") {
		t.Errorf("%s restarts a refused configuration", programUnit)
	}
}
