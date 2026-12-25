package pdftest

import (
	"fmt"
	"strings"
	"unicode/utf16"
)

// TextString is s as a text string of PDF: UTF-16 with its byte order mark, in hexadecimal.
func TextString(s string) string {
	var b strings.Builder
	b.WriteString("<FEFF")
	for _, u := range utf16.Encode([]rune(s)) {
		fmt.Fprintf(&b, "%04X", u)
	}
	b.WriteString(">")
	return b.String()
}

// Annot is an annotation of a [FormPage].
type Annot struct {
	// Entries are the entries of its dictionary besides Type, Rect, P, Parent and AP, such as
	// "/Subtype /Widget /FT /Tx /T (name) /V (value)".
	Entries string
	// Rect is its place on the page: left, bottom, right, top.
	Rect [4]int
	// Shows is the text that its appearance draws, in ASCII; "" gives it no appearance.
	Shows string
	// Off leaves it out of the fields of the form: a text annotation, or a widget that no form lists.
	Off bool
}

// Widget is a text field with a value and no appearance.
func Widget(name, value string, rect [4]int) Annot {
	return Annot{Entries: fmt.Sprintf("/Subtype /Widget /FT /Tx /T %s /V %s", TextString(name), TextString(value)), Rect: rect}
}

// Line is a line of text of a page, in ASCII.
type Line struct {
	X, Y int
	Text string
}

// FormPage is one page of a [Form].
type FormPage struct {
	Lines  []Line
	Annots []Annot
}

// RawPage is a file of one page whose annotations and fields build makes itself, as objects of d: it returns the numbers of the
// page's annotations and of the form's fields. page is the number of the page. The page shows the word "page".
func RawPage(build func(d *Doc, page int) (annots, fields []int)) []byte {
	var d Doc
	font := d.Helvetica()
	tree, page := d.Reserve(), d.Reserve()
	content := d.Stream("", "BT /F1 10 Tf 20 750 Td (page) Tj ET")
	annots, fields := build(&d, page)
	d.Set(page, fmt.Sprintf("<< /Type /Page /Parent %d 0 R /MediaBox [0 0 612 792] /Contents %d 0 R /Resources << /Font << /F1 %d 0 R >> >> /Annots [%s] >>",
		tree, content, font, refs(annots)))
	d.Set(tree, fmt.Sprintf("<< /Type /Pages /Kids [%d 0 R] /Count 1 >>", page))
	return d.Bytes(d.Add(fmt.Sprintf("<< /Type /Catalog /Pages %d 0 R /AcroForm << /Fields [%s] >> >>", tree, refs(fields))))
}

func refs(numbers []int) string {
	var b strings.Builder
	for _, n := range numbers {
		fmt.Fprintf(&b, "%d 0 R ", n)
	}
	return b.String()
}

// Field adds a widget with the entries of its dictionary besides Type, Subtype, P and Rect, its foot at y.
func (d *Doc) Field(page, y int, entries string) int {
	return d.Add(fmt.Sprintf("<< /Type /Annot /Subtype /Widget /P %d 0 R /Rect [60 %d 300 %d] %s >>", page, y, y+10, entries))
}

// State is the entry AP of a button whose state name is on: its two appearances, which draw nothing.
func (d *Doc) State(name string) string {
	empty := d.Stream("/Type /XObject /Subtype /Form /BBox [0 0 10 10] /Resources << >>", "")
	return fmt.Sprintf("/AP << /N << /%s %d 0 R /Off %d 0 R >> >>", name, empty, empty)
}

// FieldLoop is a form whose field is its own two children: the tree of fields has no end.
func FieldLoop() []byte {
	return RawPage(func(d *Doc, page int) ([]int, []int) {
		field := d.Reserve()
		d.Set(field, fmt.Sprintf("<< /FT /Tx /T (loop) /V (looped) /Kids [%d 0 R %d 0 R] >>", field, field))
		widget := d.Field(page, 700, fmt.Sprintf("/Parent %d 0 R", field))
		return []int{widget}, []int{field}
	})
}

// ParentLoop is a widget whose parents go round, with no value of its own.
func ParentLoop() []byte {
	return RawPage(func(d *Doc, page int) ([]int, []int) {
		a, b := d.Reserve(), d.Reserve()
		d.Set(a, fmt.Sprintf("<< /Parent %d 0 R >>", b))
		d.Set(b, fmt.Sprintf("<< /Parent %d 0 R >>", a))
		widget := d.Field(page, 700, fmt.Sprintf("/Parent %d 0 R", a))
		return []int{widget}, []int{a}
	})
}

// DeepFields is a text field below depth groups of fields, one the parent of the next. The outermost group holds the value.
func DeepFields(depth int) []byte {
	return RawPage(func(d *Doc, page int) ([]int, []int) {
		numbers := make([]int, depth)
		for i := range numbers {
			numbers[i] = d.Reserve()
		}
		widget := d.Field(page, 700, fmt.Sprintf("/Parent %d 0 R /FT /Tx /T (leaf)", numbers[depth-1]))
		for i, n := range numbers {
			parent, kid := "/V (deep)", widget
			if i > 0 {
				parent = fmt.Sprintf("/Parent %d 0 R", numbers[i-1])
			}
			if i < depth-1 {
				kid = numbers[i+1]
			}
			d.Set(n, fmt.Sprintf("<< %s /T (n) /Kids [%d 0 R] >>", parent, kid))
		}
		return []int{widget}, numbers[:1]
	})
}

// ManyFields is a page of n text fields, each with the value "v" and its number.
func ManyFields(n int) []byte {
	return RawPage(func(d *Doc, page int) ([]int, []int) {
		widgets := make([]int, n)
		for i := range widgets {
			widgets[i] = d.Field(page, i%700, fmt.Sprintf("/FT /Tx /T (f%d) /V (v%d)", i, i))
		}
		return widgets, widgets
	})
}

// SharedValue is one field with a value of size letters, shown by widgets widgets: far more text than the file's size.
func SharedValue(size, widgets int) []byte {
	return RawPage(func(d *Doc, page int) ([]int, []int) {
		field := d.Reserve()
		numbers := make([]int, widgets)
		for i := range numbers {
			numbers[i] = d.Field(page, i%700, fmt.Sprintf("/Parent %d 0 R", field))
		}
		d.Set(field, fmt.Sprintf("<< /FT /Tx /T (big) /V (%s) /Kids [%s] >>", strings.Repeat("a", size), refs(numbers)))
		return numbers, []int{field}
	})
}

// ChoiceFields is a page of n choice lists that share one list of options choices, "o0" and on, with the last one chosen: the
// reading of each looks at every option.
func ChoiceFields(n, options int) []byte {
	return RawPage(func(d *Doc, page int) ([]int, []int) {
		var o strings.Builder
		for i := range options {
			fmt.Fprintf(&o, "(o%d) ", i)
		}
		list := d.Add("[" + o.String() + "]")
		widgets := make([]int, n)
		for i := range widgets {
			widgets[i] = d.Field(page, i%700, fmt.Sprintf("/FT /Ch /T (c%d) /Opt %d 0 R /V (o%d)", i, list, options-1))
		}
		return widgets, widgets
	})
}

// PackedValue is a text field whose value is a compressed stream of size letters: it takes size bytes of memory to read, from a
// file of about a thousandth of that.
func PackedValue(size int) []byte {
	return RawPage(func(d *Doc, page int) ([]int, []int) {
		value := d.Stream("/Filter /FlateDecode", DeflateRepeated("", "a", size, ""))
		widget := d.Field(page, 700, fmt.Sprintf("/FT /Tx /T (packed) /V %d 0 R", value))
		return []int{widget}, []int{widget}
	})
}

// Form is a file of pages with a form. entries are further entries of the form's dictionary, such as "/NeedAppearances true".
func Form(entries string, pages ...FormPage) []byte {
	var d Doc
	font := d.Helvetica()
	resources := fmt.Sprintf("<< /Font << /F1 %d 0 R >> >>", font)
	tree := d.Reserve()
	var kids, fields []string
	for _, p := range pages {
		var c strings.Builder
		for _, l := range p.Lines {
			fmt.Fprintf(&c, "BT /F1 10 Tf %d %d Td (%s) Tj ET\n", l.X, l.Y, l.Text)
		}
		content := d.Stream("", c.String())
		page := d.Reserve()
		annots := make([]string, len(p.Annots))
		for i, a := range p.Annots {
			ap := ""
			if a.Shows != "" {
				stream := d.Stream(fmt.Sprintf("/Type /XObject /Subtype /Form /BBox [0 0 %d %d] /Resources %s",
					a.Rect[2]-a.Rect[0], a.Rect[3]-a.Rect[1], resources), "BT /F1 10 Tf 2 4 Td ("+a.Shows+") Tj ET")
				ap = fmt.Sprintf(" /AP << /N %d 0 R >>", stream)
			}
			n := d.Add(fmt.Sprintf("<< /Type /Annot %s /Rect [%d %d %d %d] /P %d 0 R%s >>", a.Entries,
				a.Rect[0], a.Rect[1], a.Rect[2], a.Rect[3], page, ap))
			annots[i] = fmt.Sprintf("%d 0 R", n)
			if !a.Off {
				fields = append(fields, annots[i])
			}
		}
		d.Set(page, fmt.Sprintf("<< /Type /Page /Parent %d 0 R /MediaBox [0 0 612 792] /Contents %d 0 R /Resources %s /Annots [%s] >>",
			tree, content, resources, strings.Join(annots, " ")))
		kids = append(kids, fmt.Sprintf("%d 0 R", page))
	}
	d.Set(tree, fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), len(kids)))
	form := d.Add(fmt.Sprintf("<< /Fields [%s] /DR %s /DA (/F1 10 Tf 0 g) %s >>", strings.Join(fields, " "), resources, entries))
	return d.Bytes(d.Add(fmt.Sprintf("<< /Type /Catalog /Pages %d 0 R /AcroForm %d 0 R >>", tree, form)))
}
