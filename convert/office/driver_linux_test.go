//go:build linux

package office_test

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"atoom.id/convert"
	"atoom.id/convert/conformance"
	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
	"atoom.id/convert/office"
	"atoom.id/convert/office/internal/officetest"
	"atoom.id/convert/office/internal/read"
)

// The tests start the built program as a child: built as released, without cgo (so that a child confines itself) and without the
// race detector (whose shadow memory no limit on data would hold).
var driverBin string

func TestMain(m *testing.M) {
	// This test binary is never a child itself: the drivers of the tests name the built program.
	dir, err := os.MkdirTemp("", "atoom-office-test-*")
	if err != nil {
		panic(err)
	}
	driverBin = filepath.Join(dir, "office")
	cmd := exec.Command("go", "build", "-o", driverBin, "./cmd/office") //nolint:gosec // this module's own program
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		_ = os.RemoveAll(dir)
		panic("cannot build the driver")
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// logs collects what a driver logs.
type logs struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

type driver struct {
	*office.Driver
	client conformance.Client
	logs   *logs
}

// start makes a driver whose children are program, and serves it in this process.
func start(t *testing.T, program string, change func(*office.Options)) driver {
	t.Helper()
	l := &logs{}
	opts := office.Options{Limits: office.DefaultLimits(), Child: []string{program}, Logger: slog.New(slog.NewTextHandler(l, nil))}
	if change != nil {
		change(&opts)
	}
	d, err := office.New(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	path, h := d.Handler()
	client, stop := conformance.InProcess(path, h)
	t.Cleanup(stop)
	return driver{d, client, l}
}

func (d driver) convert(t *testing.T, data []byte) (*convertv1alpha1.ConvertResponse, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	// The media type is what the host believes; the driver goes by the bytes.
	src := &convertv1alpha1.Source{Size: uint64(len(data)), MediaType: read.DOCX}
	return convert.Send(ctx, d.client, src, bytes.NewReader(data))
}

func (d driver) refused(t *testing.T, data []byte, want string) {
	t.Helper()
	res, err := d.convert(t, data)
	if err == nil {
		t.Fatalf("an answer (%d pieces), want %s", len(res.GetPieces()), want)
	}
	if _, reason := convert.Classify(err); reason != want {
		t.Fatalf("refused with %q (%v), want %s", reason, err, want)
	}
}

func (d driver) answers(t *testing.T, data []byte, want string) *convertv1alpha1.ConvertResponse {
	t.Helper()
	res, err := d.convert(t, data)
	if err != nil {
		t.Fatalf("refused: %v", err)
	}
	var texts []string
	for _, p := range res.GetPieces() {
		texts = append(texts, p.GetText())
	}
	if got := strings.Join(texts, "|"); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	return res
}

func TestAnswer(t *testing.T) {
	d := start(t, driverBin, nil)
	if landlock, seccomp := d.Confinement(); !landlock || !seccomp {
		t.Logf("this host gives Landlock %v, seccomp %v", landlock, seccomp)
	}
	res := d.answers(t, officetest.Of(read.XLSX, "Zeer geheim", "Совершенно секретно"), "S1\nZeer geheim|S2\nСовершенно секретно")
	if res.GetEngine().GetName() != "atoom-office" || !strings.HasPrefix(res.GetEngine().GetVersion(), "go") || res.GetBuild() == "" {
		t.Errorf("engine %v, build %q", res.GetEngine(), res.GetBuild())
	}
	if s := res.GetPieces()[1].GetSection(); s.GetUnit() != "sheet" || s.GetNumber() != 2 {
		t.Errorf("place %v", s)
	}
	for _, word := range []string{"geheim", "секретно", "S1", "sheet1.xml"} {
		if strings.Contains(d.logs.String(), word) {
			t.Errorf("the log holds %q: %s", word, d.logs)
		}
	}
}

// What a file holds that no text of the port may hold is taken out by the driver, not believed of the child.
func TestTextIsCleaned(t *testing.T) {
	d := start(t, driverBin, nil)
	d.answers(t, officetest.Of(read.DOCX, "a\u202eb\u2028c\ufeffd"), "ab\ncd")
}

func TestRefusals(t *testing.T) {
	d := start(t, driverBin, nil)
	for name, tc := range map[string]struct {
		data []byte
		want string
	}{
		"a PDF":           {[]byte("%PDF-1.7\n"), convert.ReasonKind},
		"an old document": {officetest.Compound("WordDocument", "marker"), convert.ReasonKind},
		"any zip":         {officetest.Zip(officetest.Part{Name: "a", Body: "marker"}), convert.ReasonKind},
		"short":           {[]byte("PK"), convert.ReasonKind},
		"encrypted":       {officetest.Encrypted(read.XLSX, "marker"), convert.ReasonEncrypted},
		"cut short":       {officetest.Of(read.DOCX, "marker")[:60], convert.ReasonBroken},
		"a document type": {officetest.Package("word/document.xml", officetest.TypeDocument, `<!DOCTYPE d [<!ENTITY a "a">]><d/>`), convert.ReasonBroken},
		"too deep":        {officetest.Docx(strings.Repeat("<w:sdt>", 300)+strings.Repeat("</w:sdt>", 300), nil), convert.ReasonBound},
		"a bomb":          {officetest.Docx(strings.Repeat(" ", 16<<20), nil), convert.ReasonBound},
	} {
		t.Run(name, func(t *testing.T) { d.refused(t, tc.data, tc.want) })
	}
	d.answers(t, officetest.Of(read.DOCX, "still working"), "still working")
	if strings.Contains(d.logs.String(), "marker") {
		t.Errorf("the log holds a word of a file: %s", d.logs)
	}
}

// slowFile is a text document that takes seconds to read and holds no text: the limit on the text does not end it early.
func slowFile(paragraphs int) []byte {
	var b strings.Builder
	r := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // a test file
	for range paragraphs {
		fmt.Fprintf(&b, `<w:p w:x="%x"/>`, r.Uint32()) // no two alike, so that the file does not pack too well
	}
	return officetest.Docx(b.String(), nil)
}

func TestSlow(t *testing.T) {
	file := slowFile(3_000_000)
	for name, change := range map[string]func(*office.Options){
		"by the wall time": func(o *office.Options) { o.Limits.WallMs = 200 },
		"by the CPU time":  func(o *office.Options) { o.CPUTime = time.Second; o.Limits.WallMs = 120_000 },
	} {
		t.Run(name, func(t *testing.T) {
			d := start(t, driverBin, func(o *office.Options) { o.Limits.InputBytes = 100 << 20; change(o) })
			d.refused(t, file, convert.ReasonSlow)
			d.answers(t, officetest.Of(read.DOCX, "after"), "after")
		})
	}
}

// A file that needs more memory than a child may have is over a limit.
func TestMemory(t *testing.T) {
	var shared strings.Builder
	for i := range 1_500_000 {
		fmt.Fprintf(&shared, "<x:si><x:t>%040d</x:t></x:si>", i)
	}
	file := officetest.Package("xl/workbook.xml", officetest.TypeBook, officetest.Element("x:workbook", "", ""),
		officetest.Part{Name: "xl/_rels/workbook.xml.rels", Body: officetest.Rels(officetest.Rel{ID: "s", Kind: "sharedStrings", Target: "s.xml"})},
		officetest.Part{Name: "xl/s.xml", Body: officetest.Element("x:sst", "", shared.String()), Stored: true})
	d := start(t, driverBin, func(o *office.Options) { o.Limits.InputBytes = 200 << 20; o.Limits.MemoryBytes = office.MinMemoryBytes })
	d.refused(t, file, convert.ReasonBound)
	d.answers(t, officetest.Of(read.DOCX, "after"), "after")
}

// The smallest memory limit leaves room beside what a child holds before it looks at a file: an answer of some size is read. With
// no such room the child gets no more memory at all, and even a tiny file fails now and then.
func TestLeastMemory(t *testing.T) {
	d := start(t, driverBin, func(o *office.Options) { o.Limits.MemoryBytes = office.MinMemoryBytes; o.Limits.TextBytes = 4 << 20 })
	text := strings.Repeat("0123456789abcdef", 1<<17) // 2 MiB
	res, err := d.convert(t, officetest.Of(read.DOCX, text))
	if err != nil {
		t.Fatalf("refused: %v", err)
	}
	if got := res.GetPieces(); len(got) != 1 || got[0].GetText() != text {
		t.Fatalf("got %d pieces, want the text of %d bytes in one", len(got), len(text))
	}
}

// standIn is a child that misbehaves for a file that names a way to, and is the real child for every other.
func standIn(t *testing.T) string {
	t.Helper()
	script := filepath.Join(t.TempDir(), "standin")
	body := `#!/bin/sh
PATH=/usr/bin:/bin
way=$(grep -ao 'stand-in:[a-z]*' /proc/self/fd/3 | head -n 1)
case "$way" in
stand-in:crash) kill -SEGV $$ ;;
stand-in:exit) exit 1 ;;
stand-in:spin) while :; do :; done ;;
stand-in:flood) printf 'R\003'; exec cat /dev/zero ;;
stand-in:garbage) printf 'R\003'; printf '\377\377\377\377'; exit 0 ;;
stand-in:silent) exit 0 ;;
stand-in:setup) echo "no engine" >&2; exit 12 ;;
stand-in:environment) printf 'R\003'; [ -z "$HOME$USER" ] || exit 1; exit 0 ;;
esac
exec ` + driverBin + ` "$@"
`
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil { //nolint:gosec // a program of the test
		t.Fatal(err)
	}
	return script
}

func ordered(way string) []byte {
	return officetest.Zip(officetest.Part{Name: "way", Body: "stand-in:" + way, Stored: true})
}

func TestAChildThatMisbehaves(t *testing.T) {
	d := start(t, standIn(t), func(o *office.Options) { o.Limits.WallMs = 5000 })
	for way, want := range map[string]string{
		"crash": convert.ReasonKilled, "exit": convert.ReasonKilled, "spin": convert.ReasonSlow, "flood": convert.ReasonKilled,
		"garbage": convert.ReasonKilled, "silent": convert.ReasonKilled, "setup": convert.ReasonEngine,
	} {
		t.Run(way, func(t *testing.T) {
			d.refused(t, ordered(way), want)
			d.answers(t, officetest.Of(read.DOCX, "after"), "after")
		})
	}
}

func TestNoChildNoDriver(t *testing.T) {
	if _, err := office.New(t.Context(), office.Options{Child: []string{"/bin/false"}}); err == nil {
		t.Error("a driver whose children do not work started")
	}
}

func TestOptions(t *testing.T) {
	for name, change := range map[string]func(*office.Options){
		"a page limit": func(o *office.Options) { o.Limits.Pages = 1 },
		"no wall time": func(o *office.Options) { o.Limits.WallMs = 0 },
		"little room":  func(o *office.Options) { o.Limits.MemoryBytes = 1 << 20 },
		"a CPU time":   func(o *office.Options) { o.CPUTime = time.Millisecond },
		"no input":     func(o *office.Options) { o.Limits.InputBytes = 0 },
	} {
		opts := office.Options{Limits: office.DefaultLimits(), Child: []string{driverBin}}
		change(&opts)
		if _, err := office.New(t.Context(), opts); err == nil {
			t.Errorf("%s: the driver started", name)
		}
	}
}

func TestCapabilities(t *testing.T) {
	if got := read.MediaTypes(); !slices.Contains(got, read.DOTX) || len(got) != 7 {
		t.Errorf("media types %q", got)
	}
}
