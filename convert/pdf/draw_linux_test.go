//go:build linux

package pdf_test

import (
	"bytes"
	"context"
	"fmt"
	"image/png"
	"slices"
	"strings"
	"testing"
	"time"

	"atoom.id/convert"
	"atoom.id/convert/conformance"
	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
	"atoom.id/convert/pdf"
	"atoom.id/convert/pdf/internal/pdftest"
)

// draw asks for pages as a good host does.
func (d driver) draw(t *testing.T, data []byte, side uint32, pages ...uint32) (*convertv1alpha1.DrawResponse, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	ask := &convertv1alpha1.DrawSource{
		Source: &convertv1alpha1.Source{Size: uint64(len(data)), MediaType: pdf.MediaType}, Pages: pages, MaxSide: side,
	}
	return convert.SendDraw(ctx, d.client, ask, bytes.NewReader(data))
}

func (d driver) drawn(t *testing.T, data []byte, side uint32, pages ...uint32) *convertv1alpha1.DrawResponse {
	t.Helper()
	res, err := d.draw(t, data, side, pages...)
	if err != nil {
		t.Fatalf("refused: %v", err)
	}
	return res
}

// outcomes is an answer of Draw in words: "1:picture 2:blank 3:failed-page".
func outcomes(res *convertv1alpha1.DrawResponse) string {
	all := map[uint32]string{}
	for _, p := range res.GetPictures() {
		all[p.GetPage()] = "picture"
	}
	for _, p := range res.GetBlankPages() {
		all[p] = "blank"
	}
	for _, p := range res.GetFailedPages() {
		all[p.GetPage()] = "failed-" + p.GetReason()
	}
	var out []string
	for page := range uint32(1 << 12) {
		if o, ok := all[page]; ok {
			out = append(out, fmt.Sprintf("%d:%s", page, o))
		}
	}
	return strings.Join(out, " ")
}

// form adds a form object with the matrix that draws what content says with the named objects.
func form(d *pdftest.Doc, matrix, content, objects string) int {
	return d.Stream(fmt.Sprintf("/Type /XObject /Subtype /Form /BBox [0 0 10000 10000] /Matrix [%s] /Resources << /XObject << %s >> >>",
		matrix, objects), content)
}

// onePage is a file of one page that draws the object n by the matrix.
func onePage(d *pdftest.Doc, n int, matrix, entries string) []byte {
	resources, content := pdftest.Image(n, matrix)
	return d.Bytes(d.Tree([]pdftest.Leaf{{Resources: resources, Content: content, Entries: entries}}))
}

// What pictures cover of a page is found through form objects, with their matrices, and within the page's crop box.
func TestMarksThroughForms(t *testing.T) {
	d := start(t, driverBin, nil)
	unit := "/Im %d 0 R"
	for name, tc := range map[string]struct {
		file   func(*pdftest.Doc) []byte
		marked bool
	}{
		"a picture in a form that the page scales": {func(d *pdftest.Doc) []byte {
			f := form(d, "1 0 0 1 0 0", "/Im Do", fmt.Sprintf(unit, d.Scan()))
			return onePage(d, f, pdftest.Full(), "")
		}, true},
		"a form whose own matrix scales": {func(d *pdftest.Doc) []byte {
			f := form(d, "612 0 0 792 0 0", "/Im Do", fmt.Sprintf(unit, d.Scan()))
			return onePage(d, f, "1 0 0 1 0 0", "")
		}, true},
		"forms in forms, each with a matrix": {func(d *pdftest.Doc) []byte {
			inner := form(d, "306 0 0 396 0 0", "/Im Do", fmt.Sprintf(unit, d.Scan()))
			outer := form(d, "2 0 0 2 0 0", "/F Do", fmt.Sprintf("/F %d 0 R", inner))
			return onePage(d, outer, "1 0 0 1 0 0", "")
		}, true},
		"a matrix inside a form, moved and scaled": {func(d *pdftest.Doc) []byte {
			f := form(d, "1 0 0 1 -1000 -1000", "q 612 0 0 792 1000 1000 cm /Im Do Q", fmt.Sprintf(unit, d.Scan()))
			return onePage(d, f, "1 0 0 1 0 0", "")
		}, true},
		"a whole-page picture that a form makes small": {func(d *pdftest.Doc) []byte {
			f := form(d, "0.2 0 0 0.2 0 0", "q "+pdftest.Full()+" cm /Im Do Q", fmt.Sprintf(unit, d.Scan()))
			return onePage(d, f, "1 0 0 1 0 0", "")
		}, false},
		"a picture that covers the crop box": {func(d *pdftest.Doc) []byte {
			return onePage(d, d.Scan(), "306 0 0 396 0 0", "/CropBox [0 0 306 396]")
		}, true},
		"a picture outside the page": {func(d *pdftest.Doc) []byte {
			return onePage(d, d.Scan(), "612 0 0 792 700 0", "")
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			var doc pdftest.Doc
			res := d.answered(t, tc.file(&doc))
			want := []uint32(nil)
			if tc.marked {
				want = []uint32{1}
			}
			if !slices.Equal(res.GetPicturePages(), want) || res.GetExtent().GetMarksCut() {
				t.Errorf("picture_pages %v, marks_cut %v", res.GetPicturePages(), res.GetExtent().GetMarksCut())
			}
		})
	}
}

// pagesOf makes a file of these pages with the kit's maker.
func pagesOf(t *testing.T, pages ...conformance.Page) []byte {
	t.Helper()
	data, err := pdftest.Files().Pages(pages)
	if err != nil || data == nil {
		t.Fatal("no file", err)
	}
	return data
}

func many(n int, kind conformance.PageKind) []conformance.Page {
	pages := make([]conformance.Page, n)
	for i := range pages {
		pages[i] = conformance.Page{Kind: kind}
	}
	return pages
}

// A part of a long file is marked with the file's page numbers.
func TestMarksOfAPart(t *testing.T) {
	d := start(t, driverBin, func(o *pdf.Options) { o.Limits.Pages = 2 })
	data := pagesOf(t, conformance.Page{Kind: conformance.PageScan}, conformance.Page{Kind: conformance.PageText},
		conformance.Page{Kind: conformance.PageScan}, conformance.Page{Kind: conformance.PageScan})
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	res, err := convert.Send(ctx, d.client, &convertv1alpha1.Source{Size: uint64(len(data)), MediaType: pdf.MediaType, FirstPage: 2},
		bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	e := res.GetExtent()
	if !slices.Equal(res.GetPicturePages(), []uint32{3}) || e.GetFirstPage() != 2 || e.GetPagesRead() != 2 || !e.GetInputCut() || e.GetPagesTotal() != 4 {
		t.Errorf("picture_pages %v, extent %v", res.GetPicturePages(), e)
	}
}

// More marked pages than an answer holds: the lowest 8,192, and marks_cut.
func TestMoreMarksThanAnAnswerHolds(t *testing.T) {
	d := start(t, driverBin, func(o *pdf.Options) { o.Limits.Pages, o.Limits.WallMs, o.CPUTime = 0, 120_000, time.Minute })
	res := d.answered(t, pagesOf(t, many(convert.MaxMarkedPages+1, conformance.PageScan)...))
	marked := res.GetPicturePages()
	if !res.GetExtent().GetMarksCut() || len(marked) != convert.MaxMarkedPages || marked[len(marked)-1] != convert.MaxMarkedPages {
		t.Errorf("marks_cut %v, %d marks", res.GetExtent().GetMarksCut(), len(marked))
	}
}

// A child that ends while it marks the pages gives the whole text; the marks that arrived are kept, and marks_cut says the rest.
func TestAChildThatEndsAfterTheNotes(t *testing.T) {
	d := start(t, standInBin, func(o *pdf.Options) { o.Limits.WallMs = 4000 })
	for _, how := range []string{"trap", "spin", "outside", "twice"} {
		res := d.answered(t, misbehave("marks-"+how))
		e := res.GetExtent()
		if pieces(res) != "1:the page" || !e.GetMarksCut() || e.GetTextUnread() || !slices.Equal(res.GetPicturePages(), []uint32{1}) ||
			len(res.GetPictureTextPages()) != 0 {
			t.Errorf("%s: %q, extent %v, marks %v %v", how, pieces(res), e, res.GetPicturePages(), res.GetPictureTextPages())
		}
		d.answered(t, goodFile())
	}
}

// A child that ends in its look at the drawings of fields, which comes after the marks, has given them: nothing is said to be cut
// from them, and the answer says that text may be unread. One that ends while it marks says both.
func TestAChildThatEndsInTheLookAtDrawings(t *testing.T) {
	d := start(t, standInBin, func(o *pdf.Options) { o.Limits.WallMs = 4000 })
	for mode, marksCut := range map[string]bool{"look-trap": false, "look-spin": false, "look-exit": false, "marking-trap": true} {
		res := d.answered(t, misbehave(mode))
		e := res.GetExtent()
		if pieces(res) != "1:the page" || e.GetMarksCut() != marksCut || !e.GetTextUnread() || !slices.Equal(res.GetPicturePages(), []uint32{1}) {
			t.Errorf("%s: %q, extent %v, marks %v", mode, pieces(res), e, res.GetPicturePages())
		}
		d.answered(t, goodFile())
	}
}

// A file with a page that is a picture and a field whose drawing alone shows a text has both said.
func TestMarksAndADrawnText(t *testing.T) {
	d := start(t, driverBin, nil)
	var doc pdftest.Doc
	scan := doc.Scan()
	page := doc.Reserve()
	tree := doc.Reserve()
	field := doc.Field(page, 600, fmt.Sprintf("/FT /Tx /T (a) /AP << /N %d 0 R >>", drawing(&doc, "", shows("drawn only"))))
	resources, content := pdftest.Image(scan, pdftest.Full())
	stream := doc.Stream("", content)
	doc.Set(page, fmt.Sprintf("<< /Type /Page /Parent %d 0 R /MediaBox [0 0 612 792] /Resources %s /Contents %d 0 R /Annots [%d 0 R] >>",
		tree, resources, stream, field))
	doc.Set(tree, fmt.Sprintf("<< /Type /Pages /Kids [%d 0 R] /Count 1 >>", page))
	res := d.answered(t, doc.Bytes(doc.Add(fmt.Sprintf("<< /Type /Catalog /Pages %d 0 R /AcroForm << /Fields [%d 0 R] >> >>", tree, field))))
	e := res.GetExtent()
	if !e.GetTextUnread() || e.GetMarksCut() || !slices.Equal(res.GetPicturePages(), []uint32{1}) {
		t.Errorf("%q, extent %v, marks %v", pieces(res), e, res.GetPicturePages())
	}
}

// A child that draws and does not do its work: what arrived whole and right is the answer, else the call is refused.
func TestDrawingChildrenThatMisbehave(t *testing.T) {
	d := start(t, standInBin, func(o *pdf.Options) { o.DrawWall = 3 * time.Second })
	res := d.drawn(t, misbehave("draw-one"), 100, 2, 5)
	if got := outcomes(res); got != "2:blank" {
		t.Errorf("after one page: %q", got)
	}
	for mode, want := range map[string]string{
		"other": convert.ReasonKilled, "nothing": convert.ReasonKilled, "spin": convert.ReasonSlow,
	} {
		_, err := d.draw(t, misbehave("draw-"+mode), 100, 2, 5)
		if _, reason := convert.Classify(err); reason != want {
			t.Errorf("%s: %v, want %s", mode, err, want)
		}
		d.answered(t, goodFile())
	}
}

// The parent passes on a PNG of the shape that its own child writes and nothing else: a page whose picture holds more is failed.
func TestAPictureThatIsMoreThanAPictureIsNotPassedOn(t *testing.T) {
	d := start(t, standInBin, nil)
	for mode, want := range map[string]string{
		"plain": "2:picture 5:blank", "picture": "2:failed-page", "chunk": "2:failed-page 5:blank", "trailing": "2:failed-page 5:blank",
		"sum": "2:failed-page 5:blank",
	} {
		res := d.drawn(t, misbehave("draw-"+mode), 100, 2, 5)
		if got := outcomes(res); got != want {
			t.Errorf("%s: %q, want %q", mode, got, want)
		}
	}
}

// The bound of the objects that are looked at is that of one page: pages of many objects do not fail the pages after them.
func TestManyObjectsOnEarlierPagesFailNoLaterPage(t *testing.T) {
	d := start(t, driverBin, nil)
	var doc pdftest.Doc
	leaves := make([]pdftest.Leaf, 15)
	pages := make([]uint32, len(leaves))
	for i := range leaves {
		// Objects that are not on the page: each page comes out white, and every object of it is looked at.
		leaves[i] = pdftest.Leaf{Content: strings.Repeat("-9 -9 1 1 re f ", 19_000)}
		pages[i] = uint32(i + 1)
	}
	res := d.drawn(t, doc.Bytes(doc.Tree(leaves)), 100, pages...)
	if len(res.GetBlankPages()) != len(pages) {
		t.Errorf("%q", outcomes(res))
	}
}

// Draw takes the pages of the file that are asked, of the side asked or the default, and no page beyond it.
func TestDrawTheSide(t *testing.T) {
	d := start(t, driverBin, func(o *pdf.Options) { o.MaxSide = 1000 })
	data := pagesOf(t, conformance.Page{Kind: conformance.PageScan})
	for asked, want := range map[uint32]int{0: 1000, 300: 300, 1000: 1000} {
		res := d.drawn(t, data, asked, 1)
		if len(res.GetPictures()) != 1 {
			t.Fatalf("side %d: %s", asked, outcomes(res))
		}
		cfg, err := png.DecodeConfig(bytes.NewReader(res.GetPictures()[0].GetData()))
		if err != nil || max(cfg.Width, cfg.Height) != want {
			t.Errorf("side %d: %d by %d, %v", asked, cfg.Width, cfg.Height, err)
		}
	}
}

// stamps is a page that draws the picture of a scan n times, each a little further.
func stamps(n int) []byte {
	var d pdftest.Doc
	scan := d.Scan()
	var content strings.Builder
	for i := range n {
		fmt.Fprintf(&content, "q 20 0 0 20 %d %d cm /Im Do Q\n", i%590, (i/590)%770)
	}
	return d.Bytes(d.Tree([]pdftest.Leaf{{Resources: fmt.Sprintf("<< /XObject << /Im %d 0 R >> >>", scan), Content: content.String()}}))
}

// looped is a page that draws a form that draws itself.
func looped() []byte {
	var d pdftest.Doc
	f := d.Reserve()
	d.Set(f, fmt.Sprintf("<< /Type /XObject /Subtype /Form /BBox [0 0 612 792] /Resources << /XObject << /F %d 0 R >> >> /Length 5 >>\n"+
		"stream\n/F Do\nendstream", f))
	return onePage(&d, f, "1 0 0 1 0 0", "")
}

// nested is a page that draws a form that draws a form, and so on, depth times, with a picture at the bottom.
func nested(depth int) []byte {
	var d pdftest.Doc
	next := form(&d, "1 0 0 1 0 0", "q "+pdftest.Full()+" cm /Im Do Q", fmt.Sprintf("/Im %d 0 R", d.Scan()))
	for range depth {
		next = form(&d, "1 0 0 1 0 0", "/F Do", fmt.Sprintf("/F %d 0 R", next))
	}
	return onePage(&d, next, "1 0 0 1 0 0", "")
}

// emptyForms is a page of n forms that draw nothing: the walk through them has no picture to stop at.
func emptyForms(n int) []byte {
	var d pdftest.Doc
	f := form(&d, "1 0 0 1 0 0", "0 0 m 1 1 l S", "")
	return d.Bytes(d.Tree([]pdftest.Leaf{{
		Resources: fmt.Sprintf("<< /XObject << /F %d 0 R >> >>", f), Content: strings.Repeat("/F Do\n", n),
	}}))
}

// Hostile files neither stop the driver nor take more than its bounds; each is answered, refused or cut, and the next file works.
func TestHostileDrawing(t *testing.T) {
	d := start(t, driverBin, func(o *pdf.Options) { o.DrawWall = 30 * time.Second })
	huge := pagesOf(t, conformance.Page{Kind: conformance.PageHuge})
	bomb := pagesOf(t, conformance.Page{Kind: conformance.PageBomb})
	for name, data := range map[string][]byte{
		"a huge page": huge, "a picture that expands enormously": bomb,
		"60,000 pictures on one page": stamps(60_000), "a form that draws itself": looped(), "forms nested 200 deep": nested(200),
		"60,000 forms": emptyForms(60_000), "forms that multiply": pdftest.ManyForms(12, 8),
		"a page that never ends": pdftest.Endless(1_000_000, 1000),
	} {
		t.Run(name, func(t *testing.T) {
			began := time.Now()
			res, err := d.convert(t, data)
			took := time.Since(began)
			if err != nil {
				_, reason := convert.Classify(err)
				t.Logf("Convert: %s after %v", reason, took)
				if reason == "" || reason == convert.ReasonEngine {
					t.Errorf("Convert: %v", err)
				}
			} else {
				t.Logf("Convert: marks %v %v, marks_cut %v, text_unread %v, after %v", res.GetPicturePages(), res.GetPictureTextPages(),
					res.GetExtent().GetMarksCut(), res.GetExtent().GetTextUnread(), took)
			}
			began = time.Now()
			drawn, err := d.draw(t, data, convert.MaxDrawSide, 1)
			if err != nil {
				_, reason := convert.Classify(err)
				t.Logf("Draw: %s after %v", reason, time.Since(began))
				if reason == "" || reason == convert.ReasonEngine {
					t.Errorf("Draw: %v", err)
				}
			} else {
				t.Logf("Draw: %s after %v", outcomes(drawn), time.Since(began))
			}
			d.answered(t, goodFile())
			if got := outcomes(d.drawn(t, pagesOf(t, conformance.Page{Kind: conformance.PageScan}), 100, 1)); got != "1:picture" {
				t.Errorf("the next drawing: %q", got)
			}
		})
	}
}
