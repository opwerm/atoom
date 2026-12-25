//go:build linux

// On other systems nothing imports the engine, so its module is not there to be read.

package pdf

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// moduleDigest is the SHA-256 of the PDFium module of go-pdfium [goPDFiumVersion]. When it changes, look up the PDFium version of
// the new module, then change [PDFiumVersion], the digest, and the notices together.
const moduleDigest = "f418f31e8d51cbc3619730ceb536ff45edcfd1548c57406c56af3b752d42dada"

// module is the version of a module as go.mod states it, and the directory that the build takes it from.
func module(t *testing.T, path string) (version, dir string) {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "go", "list", "-m", "-f", "{{.Version}} {{.Dir}}", path).Output() //nolint:gosec // the two paths below
	if err != nil {
		t.Fatal(err)
	}
	version, dir, ok := strings.Cut(strings.TrimSpace(string(out)), " ")
	if !ok {
		t.Fatalf("%s: %q", path, out)
	}
	return version, dir
}

// The build of an answer states the engine that is in the program.
func TestTheEngineIsTheOneThatIsStated(t *testing.T) {
	for path, want := range map[string]string{
		"github.com/klippa-app/go-pdfium": goPDFiumVersion,
		"github.com/tetratelabs/wazero":   wazeroVersion,
	} {
		if got, _ := module(t, path); got != "v"+want {
			t.Errorf("%s is %s, and the driver states %s", path, got, want)
		}
	}
	_, dir := module(t, "github.com/klippa-app/go-pdfium")
	wasm, err := os.ReadFile(filepath.Join(dir, "internal", "pdfium_wasm", "pdfium.wasm")) //nolint:gosec // a file of a module
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(wasm); hex.EncodeToString(sum[:]) != moduleDigest {
		t.Errorf("the PDFium module is another one: %x", sum)
	}
	if !strings.Contains(Notices, PDFiumVersion) {
		t.Errorf("the notices do not name %s", PDFiumVersion)
	}
}
