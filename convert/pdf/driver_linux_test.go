//go:build linux

package pdf_test

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"atoom.id/convert"
	"atoom.id/convert/pdf"
	"atoom.id/convert/pdf/internal/pdftest"
)

func TestTextAndItsPages(t *testing.T) {
	d := start(t, driverBin, nil)
	res := d.answered(t, pdftest.Text("first page", "", "third page: héllo, Здравствуй"))
	if got, want := pieces(res), "1:first page 3:third page: héllo, Здравствуй"; got != want {
		t.Errorf("pieces %q, want %q", got, want)
	}
	e := res.GetExtent()
	if e.GetPagesTotal() != 3 || e.GetPagesRead() != 3 || e.GetInputCut() || e.GetTextCut() {
		t.Errorf("extent %v", e)
	}
	if res.GetEngine().GetName() != "pdfium" || res.GetEngine().GetVersion() != pdf.PDFiumVersion || res.GetBuild() == "" {
		t.Errorf("engine %v, build %q", res.GetEngine(), res.GetBuild())
	}
	if strings.Contains(d.logs.String(), "page") && strings.Contains(d.logs.String(), "third") {
		t.Errorf("the log holds text of the file: %s", d.logs)
	}
}

// A character outside the Basic Multilingual Plane is one character of the answer, not the two halves PDFium gives.
func TestCharactersBeyondTheFirstPlane(t *testing.T) {
	d := start(t, driverBin, nil)
	const text = "a face \U0001F600, a rare sign \U00020000, a letter of mathematics \U0001D538."
	if got := pieces(d.answered(t, pdftest.Text(text))); got != "1:"+text {
		t.Errorf("pieces %q", got)
	}
}

func TestPagesOverTheLimit(t *testing.T) {
	d := start(t, driverBin, func(o *pdf.Options) { o.Limits.Pages = 2 })
	res := d.answered(t, pdftest.Text("one", "two", "three"))
	e := res.GetExtent()
	if pieces(res) != "1:one 2:two" || e.GetPagesTotal() != 3 || e.GetPagesRead() != 2 || !e.GetInputCut() {
		t.Errorf("pieces %q, extent %v", pieces(res), e)
	}
}

func TestRefusals(t *testing.T) {
	d := start(t, driverBin, nil)
	files := pdftest.Files()
	truncated, _ := files.Truncated("marker")
	garbled, _ := files.Garbled("marker")
	for name, tc := range map[string]struct {
		data []byte
		want string
	}{
		"not a PDF":         {[]byte("GIF89a and more"), convert.ReasonKind},
		"shorter than %PDF": {[]byte("%PD"), convert.ReasonKind},
		"encrypted":         {pdftest.Encrypted("marker"), convert.ReasonEncrypted},
		"truncated":         {truncated, convert.ReasonBroken},
		"garbled":           {garbled, convert.ReasonBroken},
	} {
		t.Run(name, func(t *testing.T) { d.refused(t, tc.data, tc.want) })
	}
	d.answered(t, pdftest.Text("still working"))
}

// A page that PDFium cannot load is left out; the others keep their numbers, and no mark says so.
// The conformance kit puts no very long page in its files: the driver tests that itself, with its default limits. What is read
// of such a page and what is bound is what README.md says.
func TestOneVeryLongPage(t *testing.T) {
	d := start(t, driverBin, nil)
	res := d.answered(t, pdftest.Text(strings.Repeat("abcd ", 900_000/5)))
	var total int
	for _, p := range res.GetPieces() {
		total += len(p.GetText())
	}
	if !res.GetExtent().GetTextCut() || total < 128<<10 {
		t.Errorf("a page of 900,000 characters: %d bytes, extent %v", total, res.GetExtent())
	}
	d.refused(t, pdftest.Text(strings.Repeat("abcd ", 2_000_000/5)), convert.ReasonBound)
}

func TestAPageThatFails(t *testing.T) {
	d := start(t, driverBin, nil)
	res := d.answered(t, pdftest.BrokenPage())
	e := res.GetExtent()
	if pieces(res) != "1:first 3:third" || e.GetPagesTotal() != 3 || e.GetPagesRead() != 3 || e.GetInputCut() || e.GetTextCut() {
		t.Errorf("pieces %q, extent %v", pieces(res), e)
	}
}

// A file that keeps PDFium at work ends as slow: by the wall time, or by the CPU time of the child.
func TestAFileThatKeepsPDFiumAtWorkIsSlow(t *testing.T) {
	// Ten thousand million operations: more work than any limit here.
	file := pdftest.Endless(500_000, 20_000)
	t.Logf("a file of %d bytes", len(file))
	for name, change := range map[string]func(*pdf.Options){
		"wall time": func(o *pdf.Options) { o.Limits.WallMs = 2000 },
		"CPU time":  func(o *pdf.Options) { o.CPUTime = time.Second },
	} {
		t.Run(name, func(t *testing.T) {
			d := start(t, driverBin, change)
			began := time.Now()
			d.refused(t, file, convert.ReasonSlow)
			t.Logf("slow after %v", time.Since(began))
			if time.Since(began) > 15*time.Second {
				t.Error("the limit did not hold")
			}
			d.answered(t, pdftest.Text("still working"))
		})
	}
}

// A page tree that holds itself ends, whatever PDFium makes of it: it is not waited for without end.
func TestAPageTreeThatHoldsItself(t *testing.T) {
	d := start(t, driverBin, nil)
	res, err := d.convert(t, pdftest.PageTreeLoop())
	if err == nil {
		t.Logf("answered: %d pieces, extent %v", len(res.GetPieces()), res.GetExtent())
		if len(res.GetPieces()) != 0 {
			t.Errorf("pieces of a file with no page: %v", res.GetPieces())
		}
	} else {
		_, reason := convert.Classify(err)
		t.Logf("refused: %s", reason)
		if reason != convert.ReasonBroken && reason != convert.ReasonSlow {
			t.Errorf("refused with %q", reason)
		}
	}
	d.answered(t, pdftest.Text("still working"))
}

// A small file that inflates to more than the module may hold is bound: the memory cap of the WebAssembly module ends it.
func TestADecompressionBomb(t *testing.T) {
	d := start(t, driverBin, nil)
	bomb := pdftest.Bomb(600 << 20)
	t.Logf("a file of %d bytes that inflates to 600 MiB", len(bomb))
	began := time.Now()
	d.refused(t, bomb, convert.ReasonBound)
	t.Logf("bound after %v", time.Since(began))
	d.answered(t, pdftest.Text("still working"))
}

// Far more text than the limit, from a small file, is cut and marked.
func TestAmplifiedText(t *testing.T) {
	d := start(t, driverBin, nil)
	file := pdftest.Amplified(1, 300) // 300,000 letters on one page, from one string of 1,000
	t.Logf("a file of %d bytes", len(file))
	res := d.answered(t, file)
	var total int
	for _, p := range res.GetPieces() {
		total += len(p.GetText())
		if !utf8.ValidString(p.GetText()) {
			t.Error("not UTF-8")
		}
	}
	if !res.GetExtent().GetTextCut() || total > 256<<10 || total < 128<<10 {
		t.Errorf("%d bytes of text, extent %v", total, res.GetExtent())
	}
}

// What PDFium makes of a file can grow far past the file: that is bound, too, whether it is forms or letters.
func TestAFileThatGrowsInMemory(t *testing.T) {
	d := start(t, driverBin, nil)
	for name, file := range map[string][]byte{"forms": pdftest.ManyForms(10, 30), "letters": pdftest.Amplified(1, 5000)} {
		t.Run(name, func(t *testing.T) { d.refused(t, file, convert.ReasonBound) })
	}
	d.answered(t, pdftest.Text("still working"))
}

// Under the least memory the module still reads a file, and a bigger file is bound.
func TestTheLeastMemory(t *testing.T) {
	d := start(t, driverBin, func(o *pdf.Options) { o.Limits.MemoryBytes = pdf.MinMemoryBytes })
	d.answered(t, pdftest.Text("small"))
	d.refused(t, pdftest.Bomb(100<<20), convert.ReasonBound)
}

func TestSettingsThatNoDriverStartsWith(t *testing.T) {
	for name, change := range map[string]func(*pdf.Options){
		"too little memory": func(o *pdf.Options) { o.Limits.MemoryBytes = pdf.MinMemoryBytes - 1 },
		"no wall time":      func(o *pdf.Options) { o.Limits.WallMs = 0 },
		"audio limit":       func(o *pdf.Options) { o.Limits.DurationMs = 1 },
		"part of a second":  func(o *pdf.Options) { o.CPUTime = 1500 * time.Millisecond },
		"output below text": func(o *pdf.Options) { o.OutputBytes = o.Limits.TextBytes },
		"no child":          func(o *pdf.Options) { o.Child = []string{"/nonexistent"} },
	} {
		t.Run(name, func(t *testing.T) {
			opts := pdf.Options{Limits: pdf.DefaultLimits(), Child: []string{driverBin}, Scratch: t.TempDir()}
			change(&opts)
			if d, err := pdf.New(t.Context(), opts); err == nil {
				_ = d.Close()
				t.Fatal("started")
			}
			if left, err := os.ReadDir(opts.Scratch); err != nil || len(left) != 0 {
				t.Errorf("left in the scratch: %v %v", left, err)
			}
		})
	}
}

// The scratch holds the compiled PDFium alone, read-only, and nothing of a file.
func TestTheScratch(t *testing.T) {
	scratch := t.TempDir()
	d := start(t, driverBin, func(o *pdf.Options) { o.Scratch = scratch })
	list := func() (out []string) {
		for _, f := range tree(t, scratch) {
			out = append(out, fmt.Sprintf("%s %v %d", f.path, f.mode, f.size))
		}
		return out
	}
	before := list()
	d.answered(t, pdftest.Text("a marker word"))
	if after := list(); fmt.Sprint(before) != fmt.Sprint(after) {
		t.Errorf("the scratch changed: %v then %v", before, after)
	}
	for _, f := range tree(t, scratch)[1:] {
		if f.path != "cache" && !strings.HasPrefix(f.path, "atoom-convert-pdf-") && f.mode.Perm()&0o222 != 0 {
			t.Errorf("%s can be written: %v", f.path, f.mode)
		}
	}
}
