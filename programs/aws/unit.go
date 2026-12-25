package atoomaws

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
)

// The template unit (systemd/atoom-aws@.service) runs the instance NAME of /etc/atoom/aws/NAME.json as the user atoom-aws-NAME, and
// systemd takes a user name of 31 characters at most. A longer one fails when the unit starts, before the program runs, so `check` is
// where this program can say it.
const (
	unitUserPrefix = "atoom-aws-"
	userNameMax    = 31
)

var (
	// unitSettingsDir is where the unit reads its settings; a test sets its own.
	unitSettingsDir = "/etc/atoom/aws"
	unitInstance    = regexp.MustCompile(`^[a-z0-9-]+$`)
)

// checkUnitName judges the name of a settings file that the unit would read. A file anywhere else (a rendered file that a playbook
// validates in a temporary place) has no unit, so its name says nothing.
func checkUnitName(path string) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil
	}
	name, isJSON := strings.CutSuffix(filepath.Base(abs), ".json")
	if !isJSON || filepath.Dir(abs) != unitSettingsDir {
		return nil
	}
	if longest := userNameMax - len(unitUserPrefix); len(name) > longest || !unitInstance.MatchString(name) {
		return fmt.Errorf("the unit atoom-aws@%s cannot run: its user is %s%s, and systemd takes a user name of %d characters at most; name the file with at most %d lower-case letters, digits and -",
			name, unitUserPrefix, name, userNameMax, longest)
	}
	return nil
}
