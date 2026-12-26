//go:build linux

package pdf_test

import (
	"fmt"
	"strings"
	"testing"

	"atoom.id/convert/pdf/internal/pdftest"
)

// drawing adds an appearance that shows content, with the font F1 and whatever else resources holds.
func drawing(doc *pdftest.Doc, resources, content string) int {
	font := doc.Helvetica()
	return doc.Stream(fmt.Sprintf("/Type /XObject /Subtype /Form /BBox [0 0 240 10] /Resources << /Font << /F1 %d 0 R >> %s >>",
		font, resources), content)
}

// shows is a content that writes text in one piece.
func shows(text string) string { return "BT /F1 8 Tf 2 2 Td (" + text + ") Tj ET" }

// widgets is a file of one page with a widget for each of the contents, all with the entries given and an appearance of that
// content.
func widgets(entries string, contents ...string) []byte {
	return pdftest.RawPage(func(doc *pdftest.Doc, p int) ([]int, []int) {
		var all []int
		for i, content := range contents {
			all = append(all, doc.Field(p, 700-20*i, fmt.Sprintf("/T (f%d) %s /AP << /N %d 0 R >>", i, entries, drawing(doc, "", content))))
		}
		return all, all
	})
}

// inForms is a widget with no value whose appearance holds content below levels drawings.
func inForms(levels int, content string) []byte {
	return pdftest.RawPage(func(doc *pdftest.Doc, p int) ([]int, []int) {
		n := drawing(doc, "", content)
		for range levels {
			n = drawing(doc, fmt.Sprintf("/XObject << /In %d 0 R >>", n), "q /In Do Q")
		}
		w := doc.Field(p, 600, fmt.Sprintf("/FT /Tx /T (a) /AP << /N %d 0 R >>", n))
		return []int{w}, []int{w}
	})
}

// A text field or a drop-down with no value whose appearance shows a text says so with the mark. The text itself is not taken.
func TestADrawnTextWithNoValueIsSaidToBeUnread(t *testing.T) {
	d := start(t, driverBin, nil)
	const border = "0.5 G 0 0 240 10 re S"
	for name, c := range map[string]struct {
		file   []byte
		want   string
		unread bool
	}{
		"no value":                {widgets("/FT /Tx", shows("drawn only")), "page", true},
		"an empty value":          {widgets("/FT /Tx /V ()", shows("drawn only")), "page", true},
		"a value of spaces":       {widgets("/FT /Tx /V (  )", shows("drawn only")), "page", true},
		"rich text alone":         {widgets("/FT /Tx /Ff 33554432 /RV (<p>rich</p>)", shows("rich")), "page", true},
		"a number as the value":   {widgets("/FT /Tx /V 1005", shows("1005")), "page", true},
		"a list as the value":     {widgets("/FT /Tx /V [(1007)]", shows("1007")), "page", true},
		"a drop-down":             {widgets("/FT /Ch /Ff 131072 /Opt [(red)]", shows("red")), "page", true},
		"a text in another":       {inForms(3, shows("inner")), "page", true},
		"a text far down":         {inForms(20, shows("inner")), "page", true},
		"a second widget":         {widgets("/FT /Tx", border, shows("drawn")), "page", true},
		"a value and its drawing": {widgets("/FT /Tx /V (value)", shows("other")), "page|value", false},
		// Forms that are not filled in: none of these is a text that a person sees.
		"an empty appearance":        {widgets("/FT /Tx", ""), "page", false},
		"the marks of an empty text": {widgets("/FT /Tx", "/Tx BMC EMC"), "page", false},
		"an empty string":            {widgets("/FT /Tx", "/Tx BMC q BT /F1 8 Tf 2 2 Td () Tj ET Q EMC"), "page", false},
		"spaces alone":               {widgets("/FT /Tx", shows("   ")), "page", false},
		"a border alone":             {widgets("/FT /Tx", border), "page", false},
		"a background and a border":  {widgets("/FT /Tx", "1 g 0 0 240 10 re f "+border+" /Tx BMC EMC"), "page", false},
		"a border in another":        {inForms(3, border), "page", false},
		"a text that is not painted": {widgets("/FT /Tx", "BT /F1 8 Tf 3 Tr 2 2 Td (unseen) Tj ET"), "page", false},
		"no appearance":              {pdftest.Form("", pdftest.FormPage{Annots: []pdftest.Annot{pdftest.Widget("a", "", [4]int{60, 600, 300, 610})}}), "", false},
		"a number with no appearance": {pdftest.RawPage(func(doc *pdftest.Doc, p int) ([]int, []int) {
			w := doc.Field(p, 600, "/FT /Tx /T (a) /V 1006")
			return []int{w}, []int{w}
		}), "page", false},
		"a hidden field":                   {widgets("/F 2 /FT /Tx", shows("drawn")), "page", false},
		"a field that is not to be viewed": {widgets("/F 32 /FT /Tx", shows("drawn")), "page", false},
		// A password is not kept in a file, and what its appearance shows are marks that stand for letters.
		"a password with no value": {widgets("/FT /Tx /Ff 8192", shows("******")), "page", false},
		"a list box with no value": {widgets("/FT /Ch /Opt [(red)]", shows("red")), "page", false},
		"a push button":            {widgets("/FT /Btn /Ff 65536", shows("Send")), "page", false},
	} {
		t.Run(name, func(t *testing.T) {
			if c.want == "" { // the page of this file holds no text
				res := d.answered(t, c.file)
				if pieces(res) != "" || res.GetExtent().GetTextUnread() {
					t.Errorf("pieces %q, extent %v", pieces(res), res.GetExtent())
				}
				return
			}
			check(t, d, c.file, c.want, c.unread)
		})
	}
}

// Appearances are read after every value is sent: those that cost more than a child may spend, or pass a bound, lose no value and
// set the mark.
func TestAppearancesThatCostTooMuch(t *testing.T) {
	d := start(t, driverBin, nil)
	// hostile is a file of two pages, each with a field that has a value and one that has none, whose appearance build makes.
	hostile := func(build func(doc *pdftest.Doc) int) []byte {
		var doc pdftest.Doc
		tree := doc.Reserve()
		var pages, fields strings.Builder
		for i := range 2 {
			page := doc.Reserve()
			held := doc.Field(page, 600, fmt.Sprintf("/FT /Tx /T (f%d) /V (value %d)", i, i))
			empty := doc.Field(page, 500, fmt.Sprintf("/FT /Tx /T (g%d) /AP << /N %d 0 R >>", i, build(&doc)))
			doc.Set(page, fmt.Sprintf("<< /Type /Page /Parent %d 0 R /MediaBox [0 0 612 792] /Annots [%d 0 R %d 0 R] >>", tree, held, empty))
			fmt.Fprintf(&pages, "%d 0 R ", page)
			fmt.Fprintf(&fields, "%d 0 R %d 0 R ", held, empty)
		}
		doc.Set(tree, fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count 2 >>", pages.String()))
		return doc.Bytes(doc.Add(fmt.Sprintf("<< /Type /Catalog /Pages %d 0 R /AcroForm << /Fields [%s] >> >>", tree, fields.String())))
	}
	for name, file := range map[string][]byte{
		"an appearance that draws itself": hostile(func(doc *pdftest.Doc) int {
			n := doc.Reserve()
			body := "/In Do /In Do"
			doc.Set(n, fmt.Sprintf("<< /Type /XObject /Subtype /Form /BBox [0 0 240 10] /Resources << /XObject << /In %d 0 R >> >> /Length %d >>\nstream\n%s\nendstream",
				n, len(body), body))
			return n
		}),
		"appearances in one another, ten times each": hostile(func(doc *pdftest.Doc) int {
			next := drawing(doc, "", "0 0 1 1 re f")
			for range 10 {
				next = drawing(doc, fmt.Sprintf("/XObject << /In %d 0 R >>", next), strings.Repeat("/In Do ", 10))
			}
			return next
		}),
		"more objects than are looked at": hostile(func(doc *pdftest.Doc) int {
			return drawing(doc, "", strings.Repeat("0 0 1 1 re f ", 100_001))
		}),
	} {
		t.Run(name, func(t *testing.T) {
			res := d.answered(t, file)
			if got := pieces(res); got != "1:value 0 2:value 1" || !res.GetExtent().GetTextUnread() {
				t.Errorf("pieces %q, extent %v", got, res.GetExtent())
			}
		})
	}
}

// A large form that is not filled in is not marked: every appearance of it is looked at, up to the bound of the widgets.
func TestALargeEmptyFormIsNotMarked(t *testing.T) {
	d := start(t, driverBin, nil)
	file := pdftest.RawPage(func(doc *pdftest.Doc, p int) ([]int, []int) {
		empty := drawing(doc, "", "/Tx BMC EMC")
		all := make([]int, 10_000)
		for i := range all {
			all[i] = doc.Field(p, 600, fmt.Sprintf("/FT /Tx /T (f%d) /AP << /N %d 0 R >>", i, empty))
		}
		return all, all
	})
	check(t, d, file, "page", false)
}
