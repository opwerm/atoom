//go:build linux

package child

// Drawing pages (record 0075): each page asked is drawn as a viewer shows it, in grey on white, with its annotations and form
// fields, and written as a PNG. No action of the file runs, and nothing is read of its text.

import (
	"bufio"
	"bytes"
	"image"
	"image/png"

	"github.com/klippa-app/go-pdfium"
	"github.com/klippa-app/go-pdfium/enums"
	"github.com/klippa-app/go-pdfium/references"
	"github.com/klippa-app/go-pdfium/requests"

	"atoom.id/convert/pdf/internal/wire"
)

// painter draws the pages of one file.
type painter struct {
	inst      pdfium.Pdfium
	doc       references.FPDF_DOCUMENT
	side      int
	forms     bool
	exhausted func() bool
	walk      walker
}

// drawn is what one page came out as: a picture, or blank, or why it failed.
type drawn struct {
	png    []byte
	blank  bool
	failed uint32
}

// draw writes the records of a drawing: the header and then, for each page asked in order, its picture, that it is blank or why it
// failed. It stops before the picture that would pass the most bytes.
func draw(c Config, inst pdfium.Pdfium, out *bufio.Writer, exhausted func() bool) int {
	doc, total, status := open(inst)
	if status != wire.ExitOK {
		return status
	}
	for _, n := range c.Draw {
		if int(n) > total {
			return wire.ExitRange
		}
	}
	if wire.Write(out, wire.Record{Kind: wire.Header, A: uint32(total)}) != nil { //nolint:gosec // PDFium's page count is an int32
		return wire.ExitSetup
	}
	p := &painter{inst: inst, doc: doc, side: int(c.Side), exhausted: exhausted} //nolint:gosec // at most 4096
	// A form of XFA alone is drawn by a program of its own, which nothing here runs.
	kind, err := inst.FPDF_GetFormType(&requests.FPDF_GetFormType{Document: doc})
	if err != nil {
		return failure(err)
	}
	p.forms = kind.FormType != enums.FPDF_FORMTYPE_NONE && kind.FormType != enums.FPDF_FORMTYPE_XFA_FULL
	var size uint64
	covered := 0
	for _, n := range c.Draw {
		// The bound of the objects that are looked at is that of one page here: a page is judged the same wherever it is asked.
		// The time of the call is the bound of the whole.
		p.walk = newWalker(inst)
		page, status := p.page(int(n) - 1)
		// A memory that could not grow may have left the page with less than it holds.
		if exhausted() {
			return wire.ExitMemory
		}
		if status != wire.ExitOK {
			return status
		}
		rec := wire.Record{Kind: wire.Picture, A: n, B: uint32(len(page.png)), Text: page.png} //nolint:gosec // bounded below
		switch {
		case page.failed != 0:
			rec = wire.Record{Kind: wire.Failed, A: n, B: page.failed}
		case page.blank:
			rec = wire.Record{Kind: wire.Blank, A: n}
		default:
			if size+uint64(len(page.png)) > c.DrawBytes {
				if covered == 0 {
					return wire.ExitMemory // the driver's least draw-bytes holds any picture of the largest side
				}
				return done(out, covered)
			}
			size += uint64(len(page.png))
		}
		// Each page is sent off: a child that ends on the next one has given this one.
		if wire.Write(out, rec) != nil || out.Flush() != nil {
			return wire.ExitSetup
		}
		covered++
	}
	return done(out, covered)
}

func done(out *bufio.Writer, covered int) int {
	if wire.Write(out, wire.Record{Kind: wire.DrawEnd, A: uint32(covered)}) != nil { //nolint:gosec // at most the pages asked
		return wire.ExitSetup
	}
	return wire.ExitOK
}

// failedOn is the outcome of a page on which PDFium gave an error: a module that stopped ends the child.
func failedOn(err error, why uint32) (drawn, int) {
	if !benign(err) && failure(err) == wire.ExitTrap {
		return drawn{}, wire.ExitTrap
	}
	return drawn{failed: why}, wire.ExitOK
}

// page draws the page at index i.
func (p *painter) page(i int) (drawn, int) {
	loaded, err := p.inst.FPDF_LoadPage(&requests.FPDF_LoadPage{Document: p.doc, Index: i})
	if err != nil {
		return failedOn(err, wire.FailedLoad)
	}
	defer func() { _, _ = p.inst.FPDF_ClosePage(&requests.FPDF_ClosePage{Page: loaded.Page}) }()
	// No picture shows what the text does not give as a password, or cannot tell from one.
	widgets := &annotations{inst: p.inst, doc: p.doc}
	ok, err := widgets.conceal(loaded.Page)
	if err != nil {
		return failedOn(err, wire.FailedLoad)
	}
	if !ok {
		return drawn{failed: wire.FailedLoad}, wire.ExitOK
	}
	if p.exhausted() {
		return drawn{}, wire.ExitMemory
	}
	// The longer side is exactly p.side. Grey is on white, and PDFium draws what it cannot decode as nothing.
	res, err := p.inst.RenderPageInPixels(&requests.RenderPageInPixels{
		Page: requests.Page{ByReference: &loaded.Page}, Width: p.side, Height: p.side,
		RenderFlags: enums.FPDF_RENDER_FLAG_ANNOT, RenderForm: p.forms, Document: &p.doc,
		ImageFormat: requests.RenderImageFormatGrayscale,
	})
	if err != nil {
		return failedOn(err, wire.FailedLoad)
	}
	defer res.Cleanup()
	img, ok := res.Result.RenderedImage.(*image.Gray)
	if !ok {
		return drawn{}, wire.ExitSetup
	}
	if p.exhausted() {
		return drawn{}, wire.ExitMemory
	}
	if oneColour(img) {
		return p.blank(loaded.Page)
	}
	var out bytes.Buffer
	if err := png.Encode(&out, img); err != nil {
		return drawn{}, wire.ExitSetup
	}
	return drawn{png: out.Bytes()}, wire.ExitOK
}

func oneColour(img *image.Gray) bool {
	b := img.Bounds()
	first := img.Pix[img.PixOffset(b.Min.X, b.Min.Y)]
	for y := b.Min.Y; y < b.Max.Y; y++ {
		row := img.Pix[img.PixOffset(b.Min.X, y):][:b.Dx()]
		for _, v := range row {
			if v != first {
				return false
			}
		}
	}
	return true
}

// blank tells a page that is really of one colour from one whose pictures PDFium could not decode: it is asked for the bitmap of
// each image object, as PDFium reports success for a drawing that left a picture out.
func (p *painter) blank(page references.FPDF_PAGE) (drawn, int) {
	decoded := true
	cut, err := p.walk.onPage(page, func(obj references.FPDF_PAGEOBJECT, _ matrix) (bool, error) {
		got, err := p.inst.FPDFImageObj_GetBitmap(&requests.FPDFImageObj_GetBitmap{ImageObject: obj})
		if err != nil {
			if benign(err) {
				decoded = false
				return false, nil
			}
			return false, err
		}
		_, err = p.inst.FPDFBitmap_Destroy(&requests.FPDFBitmap_Destroy{Bitmap: got.Bitmap})
		return !p.exhausted(), err
	})
	if err != nil {
		return failedOn(err, wire.FailedPicture)
	}
	// A page with more objects than are looked at is not known to be blank.
	if !decoded || cut {
		return drawn{failed: wire.FailedPicture}, wire.ExitOK
	}
	return drawn{blank: true}, wire.ExitOK
}
