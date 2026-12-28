package secretfile_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"atoom.id/common/secretfile"
)

func file(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRead(t *testing.T) {
	for _, content := range []string{"a", " a \n\n", "\n", "a\x00b", "12345678"} {
		b, err := secretfile.Read(file(t, content), 8)
		if err != nil || string(b) != content {
			t.Errorf("%q: %q, %v", content, b, err)
		}
	}
	if _, err := secretfile.Read(file(t, ""), 8); !errors.Is(err, secretfile.ErrEmpty) {
		t.Errorf("an empty file: %v", err)
	}
	if b, err := secretfile.Read(file(t, "123456789"), 8); err == nil || b != nil {
		t.Errorf("a file above the limit: %q, %v", b, err)
	}
	if _, err := secretfile.Read(file(t, "a"), 0); err == nil {
		t.Error("no limit is taken")
	}
}

func TestReadLine(t *testing.T) {
	for content, want := range map[string]string{"s3cr3t": "s3cr3t", "s3cr3t\n": "s3cr3t", "s3cr3t\r\n": "s3cr3t", " s3 cr3t \n": " s3 cr3t "} {
		if s, err := secretfile.ReadLine(file(t, content), 64); err != nil || s != want {
			t.Errorf("%q: %q, %v", content, s, err)
		}
	}
	for _, content := range []string{"", "\n", "\r\n", "a\nb", "a\nb\n", "a\n\n", "a\r", "a\rb", "a\x00", strings.Repeat("a", 65)} {
		if s, err := secretfile.ReadLine(file(t, content), 64); err == nil || s != "" {
			t.Errorf("%q: %q, %v", content, s, err)
		}
	}
}

// The files of a mounted Kubernetes Secret are links, and everybody in the container may read them.
func TestLinkAndMode(t *testing.T) {
	target := file(t, "s\n")
	if err := os.Chmod(target, 0o644); err != nil { //nolint:gosec // the case under test
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if s, err := secretfile.ReadLine(link, 8); err != nil || s != "s" {
		t.Errorf("%q, %v", s, err)
	}
}

// A person may give the secret itself where the path of its file belongs, and a file may hold a secret that is refused: no error
// repeats either.
func TestErrorsRepeatNothing(t *testing.T) {
	const given = "not-a-file-but-a-token"
	dir := filepath.Join(t.TempDir(), given)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	paths := map[string]string{
		"absent":    given,
		"below":     filepath.Join(file(t, "x"), given),
		"directory": dir,
		"too long":  strings.Repeat(given, 1000),
		"zero byte": given + "\x00",
		"two lines": file(t, given+"\n"+given),
		"too large": file(t, strings.Repeat(given, 10)),
	}
	for what, path := range paths {
		_, err := secretfile.ReadLine(path, 64)
		if err == nil || strings.Contains(err.Error(), given) {
			t.Errorf("%s: %v", what, err)
		}
	}
	if _, err := secretfile.Read(given, 8); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("an absent file: %v", err)
	}
	if _, err := secretfile.Read("", 8); err == nil {
		t.Error("no path is taken")
	}
}
