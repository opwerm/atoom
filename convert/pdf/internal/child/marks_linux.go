//go:build linux

package child

// Which pages are pictures (record 0075). What is covered is the union of the boxes of the image objects of a page, those inside
// form objects among them; no image is decoded for it. A page is marked after its text is written and sent: whatever happens here,
// that text is in the driver's hands.

import (
	"bufio"
	"math"
	"unicode"

	"github.com/klippa-app/go-pdfium"
	"github.com/klippa-app/go-pdfium/enums"
	"github.com/klippa-app/go-pdfium/references"
	"github.com/klippa-app/go-pdfium/requests"

	"atoom.id/convert"
	"atoom.id/convert/pdf/internal/wire"
)

// The rules of the two lists, and the bounds of the walk through the objects of pages. The library keeps a handle of every object
// that was looked at until the process ends, so the walk of one file is bounded as a whole.
const (
	// enoughOfText is how many characters, white space not counted, are the text of a page.
	enoughOfText = 32
	// cellsSide is the side of the grid on which what pictures cover of a page is counted.
	cellsSide = 100
	// The cells that pictures must cover of a page with little text, and of one with text.
	coverMarked = cellsSide * cellsSide / 4
	coverText   = cellsSide * cellsSide * 3 / 4

	maxPageObjects = 20_000  // the objects of one page that are looked at
	maxFileObjects = 250_000 // those of one file
	maxFormDepth   = 16      // forms in forms
)

// enoughText reports whether text has enough characters to be the text of a page.
func enoughText(text string) bool {
	n := 0
	for _, c := range text {
		if !unicode.IsSpace(c) {
			if n++; n >= enoughOfText {
				return true
			}
		}
	}
	return false
}

// matrix maps the coordinates of a form to those of what holds it, as PDF writes it: [a b c d e f].
type matrix struct{ a, b, c, d, e, f float64 }

var identity = matrix{a: 1, d: 1}

// then is m followed by n.
func (m matrix) then(n matrix) matrix {
	return matrix{
		a: m.a*n.a + m.b*n.c, b: m.a*n.b + m.b*n.d,
		c: m.c*n.a + m.d*n.c, d: m.c*n.b + m.d*n.d,
		e: m.e*n.a + m.f*n.c + n.e, f: m.e*n.b + m.f*n.d + n.f,
	}
}

// box is a rectangle with x0 <= x1 and y0 <= y1.
type box struct{ x0, y0, x1, y1 float64 }

// apply is the box around b as m maps it.
func (m matrix) apply(b box) box {
	out := box{math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)}
	for _, p := range [4][2]float64{{b.x0, b.y0}, {b.x1, b.y0}, {b.x0, b.y1}, {b.x1, b.y1}} {
		x, y := m.a*p[0]+m.c*p[1]+m.e, m.b*p[0]+m.d*p[1]+m.f
		out = box{min(out.x0, x), min(out.y0, y), max(out.x1, x), max(out.y1, y)}
	}
	return out
}

// grid counts the cells of a page whose middle lies in a box.
type grid struct {
	page    box
	covered int
	cell    [cellsSide * cellsSide]bool
}

// span are the cells, from and to, whose middle lies in from..to of a side that starts at start and is size long.
func span(from, to, start, size float64) (int, int) {
	lo := math.Ceil((from-start)/size*cellsSide - 0.5)
	hi := math.Floor((to-start)/size*cellsSide-0.5) + 1
	// Not a number, as of a matrix that is none, is no cell.
	if !(lo < cellsSide && hi > 0) { // the negation holds for NaN too
		return 0, 0
	}
	return int(max(lo, 0)), int(min(hi, cellsSide))
}

func (g *grid) add(b box) {
	w, h := g.page.x1-g.page.x0, g.page.y1-g.page.y0
	if !(w > 0 && h > 0) { // the negation holds for NaN too
		return
	}
	x0, x1 := span(b.x0, b.x1, g.page.x0, w)
	y0, y1 := span(b.y0, b.y1, g.page.y0, h)
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			if i := y*cellsSide + x; !g.cell[i] {
				g.cell[i] = true
				g.covered++
			}
		}
	}
}

// walker goes through the objects of pages.
type walker struct {
	inst pdfium.Pdfium
	page int // the objects that may still be looked at on this page
	file int // and in this file
}

func newWalker(inst pdfium.Pdfium) walker { return walker{inst: inst, file: maxFileObjects} }

// images gives every image object of an object list to see, with the matrix to the page; see returns false to stop. cut says that
// objects were left out: a bound was reached, or PDFium gave no object.
func (w *walker) images(count int, object func(int) (references.FPDF_PAGEOBJECT, error), to matrix, depth int,
	see func(references.FPDF_PAGEOBJECT, matrix) (bool, error),
) (cut, stop bool, err error) {
	for i := range count {
		if w.page <= 0 || w.file <= 0 {
			return true, false, nil
		}
		w.page--
		w.file--
		obj, err := object(i)
		if err != nil {
			if benign(err) {
				cut = true
				continue
			}
			return cut, false, err
		}
		kind, err := w.inst.FPDFPageObj_GetType(&requests.FPDFPageObj_GetType{PageObject: obj})
		if err != nil {
			if benign(err) {
				cut = true
				continue
			}
			return cut, false, err
		}
		switch kind.Type {
		case enums.FPDF_PAGEOBJ_IMAGE:
			more, err := see(obj, to)
			if err != nil || !more {
				return cut, true, err
			}
		case enums.FPDF_PAGEOBJ_FORM:
			inner, stop, err := w.form(obj, to, depth, see)
			cut = cut || inner
			if err != nil || stop {
				return cut, stop, err
			}
		}
	}
	return cut, false, nil
}

// form walks the objects of a form object.
func (w *walker) form(obj references.FPDF_PAGEOBJECT, to matrix, depth int,
	see func(references.FPDF_PAGEOBJECT, matrix) (bool, error),
) (cut, stop bool, err error) {
	if depth == maxFormDepth {
		return true, false, nil
	}
	m, err := w.inst.FPDFPageObj_GetMatrix(&requests.FPDFPageObj_GetMatrix{PageObject: obj})
	if err != nil {
		if benign(err) {
			return true, false, nil
		}
		return false, false, err
	}
	count, err := w.inst.FPDFFormObj_CountObjects(&requests.FPDFFormObj_CountObjects{PageObject: obj})
	if err != nil {
		if benign(err) {
			return true, false, nil
		}
		return false, false, err
	}
	n := m.Matrix
	inner := matrix{float64(n.A), float64(n.B), float64(n.C), float64(n.D), float64(n.E), float64(n.F)}.then(to)
	return w.images(count.Count, func(i int) (references.FPDF_PAGEOBJECT, error) {
		got, err := w.inst.FPDFFormObj_GetObject(&requests.FPDFFormObj_GetObject{PageObject: obj, Index: uint64(i)}) //nolint:gosec // not negative
		if err != nil {
			return "", err
		}
		return got.PageObject, nil
	}, inner, depth+1, see)
}

// onPage walks the image objects of a loaded page.
func (w *walker) onPage(page references.FPDF_PAGE, see func(references.FPDF_PAGEOBJECT, matrix) (bool, error)) (cut bool, err error) {
	ref := requests.Page{ByReference: &page}
	count, err := w.inst.FPDFPage_CountObjects(&requests.FPDFPage_CountObjects{Page: ref})
	if err != nil {
		if benign(err) {
			return true, nil
		}
		return false, err
	}
	w.page = maxPageObjects
	cut, _, err = w.images(count.Count, func(i int) (references.FPDF_PAGEOBJECT, error) {
		got, err := w.inst.FPDFPage_GetObject(&requests.FPDFPage_GetObject{Page: ref, Index: i})
		if err != nil {
			return "", err
		}
		return got.PageObject, nil
	}, identity, 0, see)
	return cut, err
}

// marker writes which pages are pictures.
type marker struct {
	inst      pdfium.Pdfium
	doc       references.FPDF_DOCUMENT
	out       *bufio.Writer
	exhausted func() bool
	// stop says that the time of this reading is used up.
	stop func() bool
	walk walker
	// cut says that a page that may belong to a list is not in it.
	cut bool
}

// mark marks the pages of few characters, which a host has read, and then those with text. Each kind holds at most one more than the
// port's most, the lowest first: the driver keeps the lowest of both (convert.CutMarks).
func (m *marker) mark(few, many []int) int {
	m.walk = newWalker(m.inst)
	for _, list := range []struct {
		pages []int
		kind  uint32
		cover int
	}{{few, wire.MarkPicture, coverMarked}, {many, wire.MarkPictureText, coverText}} {
		marked := 0
		for _, i := range list.pages {
			if m.stop() || m.exhausted() || m.walk.file <= 0 || marked > convert.MaxMarkedPages {
				m.cut = true
				break
			}
			is, status := m.picture(i, list.cover)
			if status != wire.ExitOK {
				return status
			}
			if !is {
				continue
			}
			marked++
			rec := wire.Record{Kind: wire.Mark, A: uint32(i + 1), B: list.kind} //nolint:gosec // a page of the file
			if wire.Write(m.out, rec) != nil || m.out.Flush() != nil {
				return wire.ExitSetup
			}
		}
	}
	// What was walked when the memory could not grow may hold less than the pages do.
	m.cut = m.cut || m.exhausted()
	return wire.ExitOK
}

// picture reports whether pictures cover at least cover cells of the page i.
func (m *marker) picture(i, cover int) (is bool, status int) {
	loaded, err := m.inst.FPDF_LoadPage(&requests.FPDF_LoadPage{Document: m.doc, Index: i})
	if err != nil {
		return false, m.gave(err)
	}
	defer func() { _, _ = m.inst.FPDF_ClosePage(&requests.FPDF_ClosePage{Page: loaded.Page}) }()
	bounds, err := m.inst.FPDF_GetPageBoundingBox(&requests.FPDF_GetPageBoundingBox{Page: requests.Page{ByReference: &loaded.Page}})
	if err != nil {
		return false, m.gave(err)
	}
	r := bounds.Rect
	g := &grid{page: box{
		float64(min(r.Left, r.Right)), float64(min(r.Top, r.Bottom)), float64(max(r.Left, r.Right)), float64(max(r.Top, r.Bottom)),
	}}
	cut, err := m.walk.onPage(loaded.Page, func(obj references.FPDF_PAGEOBJECT, to matrix) (bool, error) {
		b, err := m.inst.FPDFPageObj_GetBounds(&requests.FPDFPageObj_GetBounds{PageObject: obj})
		if err != nil {
			if benign(err) {
				m.cut = true
				return true, nil
			}
			return false, err
		}
		g.add(to.apply(box{float64(b.Left), float64(b.Bottom), float64(b.Right), float64(b.Top)}))
		return g.covered < cover, nil // nothing more to learn
	})
	if err != nil {
		return false, m.gave(err)
	}
	if g.covered >= cover {
		return true, wire.ExitOK
	}
	m.cut = m.cut || cut
	return false, wire.ExitOK
}

// gave is what an error of PDFium on a page means for the marks: a module that stopped ends the child, and every other error leaves
// the page unmarked, which the answer says.
func (m *marker) gave(err error) int {
	if !benign(err) && failure(err) == wire.ExitTrap {
		return wire.ExitTrap
	}
	m.cut = true
	return wire.ExitOK
}
