package atoomaws

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckSaysWhenTheUnitCannotRunAName(t *testing.T) {
	dir, elsewhere := t.TempDir(), t.TempDir()
	previous := unitSettingsDir
	unitSettingsDir = dir
	t.Cleanup(func() { unitSettingsDir = previous })
	const document = `{"drivers":[{"name":"a","driver":"source-ssm","socket":"/s/a"}]}`
	check := func(dir, file string) (int, string) {
		path := filepath.Join(dir, file)
		if err := os.WriteFile(path, []byte(document), 0o600); err != nil {
			t.Fatal(err)
		}
		code, _, errb := invoke("check", "--config", path)
		return code, errb
	}
	longest := strings.Repeat("n", 21)
	for _, file := range []string{longest + ".json", "keys-2.json"} {
		if code, errb := check(dir, file); code != 0 {
			t.Errorf("%s: %d %q", file, code, errb)
		}
	}
	for _, file := range []string{longest + "n.json", "Keys.json", "a_b.json", "a.b.json"} {
		if code, errb := check(dir, file); code != 2 || !strings.Contains(errb, "at most 21") {
			t.Errorf("%s: %d %q", file, code, errb)
		}
		// A file that no unit reads has any name.
		if code, errb := check(elsewhere, file); code != 0 {
			t.Errorf("%s elsewhere: %d %q", file, code, errb)
		}
	}
}
