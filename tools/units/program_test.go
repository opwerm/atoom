package units

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A start of the program's template unit that fails is tried again without an end, and a refused configuration is not tried again. What this
// does under a systemd is tools/scripts/systemd-atoom-aws.sh.
func TestTheProgramUnitRetriesAFailedStartAndNotARefusedOne(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(root, programUnit))
	if err != nil {
		t.Fatal(err)
	}
	unit, _, _ := strings.Cut(string(b), "[Service]")
	lines := strings.Split(string(b), "\n")
	for _, want := range []string{"StartLimitIntervalSec=0"} {
		if !slices.Contains(strings.Split(unit, "\n"), want) {
			t.Errorf("%s has no line %q in [Unit]", programUnit, want)
		}
	}
	for _, want := range []string{"Restart=on-failure", "RestartSec=5", "RestartSteps=6", "RestartMaxDelaySec=5min", "RestartPreventExitStatus=2"} {
		if !slices.Contains(lines, want) {
			t.Errorf("%s has no line %q", programUnit, want)
		}
	}
}
