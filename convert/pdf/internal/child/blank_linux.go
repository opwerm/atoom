//go:build linux

package child

// A text field or a drop-down with no value can show a text all the same: its appearance, a drawing that the file holds beside the
// value, is what a person sees. That text is not read, and the answer says so. The appearances are only parsed, to learn whether
// they hold text: nothing of them goes into the answer, and nothing of the document is changed. It is done when the page text and
// every value are sent, so that whatever an appearance does to the child costs none of them.

import (
	"github.com/klippa-app/go-pdfium/enums"
	"github.com/klippa-app/go-pdfium/references"
	"github.com/klippa-app/go-pdfium/requests"

	"atoom.id/convert/pdf/internal/wire"
)

// The bounds of the look at the appearances of one file, besides maxFields, which holds their number: no more widgets than that are
// read. Past one of them the answer says that text was left unread, as it may be.
const (
	maxDrawn = 100_000 // the objects of all appearances that are looked at
	maxDepth = 8       // drawings inside drawings
)

// widgetAt is a widget: the index of its page, and its own among the annotations of that page.
type widgetAt struct{ page, annot int }

// lookAtDrawings sets unread when the appearance of one of the widgets with no value shows text. cut says that values were left out
// at a limit: no appearance is parsed then, because a child that ended there would not have said it.
func (a *annotations) lookAtDrawings(cut bool) (status int) {
	// The mark is one for the whole file: once it is set, there is nothing more to learn.
	if a.unread || len(a.blank) == 0 {
		return wire.ExitOK
	}
	if cut {
		a.unread = true
		return wire.ExitOK
	}
	left := maxDrawn
	for start := 0; start < len(a.blank) && !a.unread && !a.over(); {
		end := start + 1
		for end < len(a.blank) && a.blank[end].page == a.blank[start].page {
			end++
		}
		if err := a.lookAtPage(a.blank[start:end], &left); err != nil {
			if code := failure(err); code == wire.ExitTrap {
				return code
			}
			a.unread = true
		}
		start = end
	}
	return wire.ExitOK
}

// lookAtPage looks at the appearances of widgets of one page.
func (a *annotations) lookAtPage(widgets []widgetAt, left *int) error {
	loaded, err := a.inst.FPDF_LoadPage(&requests.FPDF_LoadPage{Document: a.doc, Index: widgets[0].page})
	if err != nil {
		return err
	}
	defer func() { _, _ = a.inst.FPDF_ClosePage(&requests.FPDF_ClosePage{Page: loaded.Page}) }()
	ref := requests.Page{ByReference: &loaded.Page}
	for _, w := range widgets {
		if a.unread || a.over() {
			break
		}
		if err := a.annot(ref, w.annot, func(an references.FPDF_ANNOTATION, _ enums.FPDF_ANNOTATION_SUBTYPE) error {
			return a.appearance(an, left)
		}); err != nil {
			return err
		}
	}
	return nil
}

// appearance sets unread when the appearance of the annotation shows text.
func (a *annotations) appearance(an references.FPDF_ANNOTATION, left *int) error {
	count, err := a.inst.FPDFAnnot_GetObjectCount(&requests.FPDFAnnot_GetObjectCount{Annotation: an})
	if err != nil {
		if benign(err) {
			return nil
		}
		return err
	}
	for i := 0; i < count.Count && !a.unread; i++ {
		got, err := a.inst.FPDFAnnot_GetObject(&requests.FPDFAnnot_GetObject{Annotation: an, Index: i})
		if err != nil {
			if benign(err) {
				continue
			}
			return err
		}
		if err := a.drawnObject(got.PageObject, 0, left); err != nil {
			return err
		}
	}
	return nil
}

// drawnObject sets unread when the object is a text that a person sees, or holds one.
func (a *annotations) drawnObject(object references.FPDF_PAGEOBJECT, depth int, left *int) error {
	if *left--; *left < 0 || depth > maxDepth {
		a.unread = true
		return nil
	}
	if a.over() {
		return nil
	}
	kind, err := a.inst.FPDFPageObj_GetType(&requests.FPDFPageObj_GetType{PageObject: object})
	if err != nil {
		return err
	}
	switch kind.Type {
	case enums.FPDF_PAGEOBJ_TEXT:
		return a.drawnText(object)
	case enums.FPDF_PAGEOBJ_FORM:
		count, err := a.inst.FPDFFormObj_CountObjects(&requests.FPDFFormObj_CountObjects{PageObject: object})
		if err != nil {
			return err
		}
		for i := 0; i < count.Count && !a.unread; i++ {
			got, err := a.inst.FPDFFormObj_GetObject(&requests.FPDFFormObj_GetObject{PageObject: object, Index: uint64(i)})
			if err != nil {
				return err
			}
			if err := a.drawnObject(got.PageObject, depth+1, left); err != nil {
				return err
			}
		}
	}
	return nil
}

// drawnText sets unread when the text object takes room on the page and is painted: spaces alone have no height, and a text in the
// mode that paints nothing is not seen.
func (a *annotations) drawnText(object references.FPDF_PAGEOBJECT) error {
	mode, err := a.inst.FPDFTextObj_GetTextRenderMode(&requests.FPDFTextObj_GetTextRenderMode{PageObject: object})
	if err != nil {
		if !benign(err) {
			return err
		}
	} else if mode.TextRenderMode == enums.FPDF_TEXTRENDERMODE_INVISIBLE || mode.TextRenderMode == enums.FPDF_TEXTRENDERMODE_CLIP {
		return nil
	}
	b, err := a.inst.FPDFPageObj_GetBounds(&requests.FPDFPageObj_GetBounds{PageObject: object})
	if err != nil {
		if benign(err) {
			return nil
		}
		return err
	}
	a.unread = a.unread || b.Top > b.Bottom && b.Right > b.Left
	return nil
}
