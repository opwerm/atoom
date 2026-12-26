//go:build linux

package pdf_test

import (
	"crypto/sha256"
	"fmt"
	"testing"

	"atoom.id/convert/pdf/internal/pdftest"
)

// The flag of a password field.
const passwordFlag = 1 << 13

// formed is a file of one page with a line of its own, the widgets and the fields that build makes, and a form with the entries.
func formed(entries string, build func(d *pdftest.Doc, page int) (annots, fields []int)) []byte {
	var d pdftest.Doc
	font := d.Helvetica()
	tree, page := d.Reserve(), d.Reserve()
	content := d.Stream("", "2 w 30 100 m 580 100 l S")
	annots, fields := build(&d, page)
	d.Set(page, fmt.Sprintf("<< /Type /Page /Parent %d 0 R /MediaBox [0 0 612 792] /Contents %d 0 R /Annots [%s] >>", tree, content, numbers(annots)))
	d.Set(tree, fmt.Sprintf("<< /Type /Pages /Kids [%d 0 R] /Count 1 >>", page))
	return d.Bytes(d.Add(fmt.Sprintf("<< /Type /Catalog /Pages %d 0 R /AcroForm << /Fields [%s] /DR << /Font << /F1 %d 0 R >> >> /DA (/F1 24 Tf 0 g) %s >> >>",
		tree, numbers(fields), font, entries)))
}

func numbers(all []int) (out string) {
	for _, n := range all {
		out += fmt.Sprintf("%d 0 R ", n)
	}
	return out
}

// widgetOf adds a widget with the entries.
func widgetOf(d *pdftest.Doc, page int, entries string) int {
	return d.Add(fmt.Sprintf("<< /Type /Annot /Subtype /Widget /P %d 0 R /Rect [60 500 500 540] /DA (/F1 24 Tf 0 g) %s >>", page, entries))
}

// appearance is the entry AP of a widget that draws value in plain letters.
func appearance(d *pdftest.Doc, value string) string {
	font := d.Helvetica()
	n := d.Stream(fmt.Sprintf("/Type /XObject /Subtype /Form /BBox [0 0 440 40] /Resources << /Font << /F1 %d 0 R >> >>", font),
		"BT /F1 24 Tf 5 10 Td ("+value+") Tj ET")
	return fmt.Sprintf("/AP << /N %d 0 R >>", n)
}

// parented is a field with a value and one widget below it.
func parented(entries, fieldEntries string, widgetEntries func(d *pdftest.Doc, value string) string, listed bool) func(string) []byte {
	return func(value string) []byte {
		return formed(entries, func(d *pdftest.Doc, page int) ([]int, []int) {
			field := d.Reserve()
			w := widgetOf(d, page, fmt.Sprintf("/Parent %d 0 R %s", field, widgetEntries(d, value)))
			d.Set(field, fmt.Sprintf("<< /FT /Tx /T (p) /V (%s) /DA (/F1 24 Tf 0 g) %s /Kids [%d 0 R] >>", value, fieldEntries, w))
			if !listed {
				return []int{w}, nil
			}
			return []int{w}, []int{field}
		})
	}
}

// merged is a widget that is its own field.
func merged(entries string, extra func(d *pdftest.Doc, value string) string, listed bool) func(string) []byte {
	return func(value string) []byte {
		return formed("", func(d *pdftest.Doc, page int) ([]int, []int) {
			w := widgetOf(d, page, fmt.Sprintf("%s /T (p) /V (%s) %s", entries, value, extra(d, value)))
			if !listed {
				return []int{w}, nil
			}
			return []int{w}, []int{w}
		})
	}
}

func plainly(entries string) func(*pdftest.Doc, string) string {
	return func(*pdftest.Doc, string) string { return entries }
}

func withAppearance(entries string) func(*pdftest.Doc, string) string {
	return func(d *pdftest.Doc, value string) string { return entries + " " + appearance(d, value) }
}

// picture is what Draw gives of the first page of a file, as a text that two answers can be compared by.
func picture(t *testing.T, d driver, file []byte) string {
	t.Helper()
	res := d.drawn(t, file, 800, 1)
	if p := res.GetPictures(); len(p) == 1 {
		return fmt.Sprintf("picture %x", sha256.Sum256(p[0].GetData()))
	}
	return outcomes(res)
}

// No picture shows what the text does not give as a password, or cannot tell from one: two files that differ in the value alone
// give the same picture. The same files without the flag give two pictures, so the value is one that would be seen.
func TestNoPictureShowsAPassword(t *testing.T) {
	d := start(t, driverBin, nil)
	const first, second = "hunter2SECRET", "WWWWmmmm1111"
	flag := func(on bool) string {
		if on {
			return fmt.Sprintf("/Ff %d", passwordFlag)
		}
		return "/Ff 0"
	}
	for name, shape := range map[string]func(secret bool) func(string) []byte{
		"the flag on the field": func(on bool) func(string) []byte { return parented("", flag(on), plainly(""), true) },
		"the flag on the widget alone": func(on bool) func(string) []byte {
			return parented("", "", plainly(flag(on)), true)
		},
		"its own drawing in plain letters": func(on bool) func(string) []byte {
			return merged("/FT /Tx "+flag(on), withAppearance(""), true)
		},
		"its own drawing below a field": func(on bool) func(string) []byte {
			return parented("", "", withAppearance(flag(on)), true)
		},
		"drawings asked to be made anew": func(on bool) func(string) []byte {
			return parented("/NeedAppearances true", flag(on), withAppearance(""), true)
		},
		"a widget that the form does not list": func(on bool) func(string) []byte { return merged("/FT /Tx "+flag(on), plainly(""), false) },
		"a field that the form does not list":  func(on bool) func(string) []byte { return parented("", flag(on), plainly(""), false) },
		"a merged field and widget":            func(on bool) func(string) []byte { return merged("/FT /Tx "+flag(on), plainly(""), true) },
		"an inherited flag": func(on bool) func(string) []byte {
			return func(value string) []byte {
				return formed("", func(doc *pdftest.Doc, page int) ([]int, []int) {
					top, field := doc.Reserve(), doc.Reserve()
					w := widgetOf(doc, page, fmt.Sprintf("/Parent %d 0 R", field))
					doc.Set(field, fmt.Sprintf("<< /Parent %d 0 R /T (q) /Kids [%d 0 R] >>", top, w))
					doc.Set(top, fmt.Sprintf("<< /FT /Tx /T (p) /V (%s) /DA (/F1 24 Tf 0 g) %s /Kids [%d 0 R] >>", value, flag(on), field))
					return []int{w}, []int{top}
				})
			}
		},
		// Such a widget is of no field that PDFium finds by its name: it is not drawn at all.
		"a drawing listed by a field that it does not name": func(on bool) func(string) []byte {
			kind := "/FT /Tx "
			if on {
				kind = ""
			}
			return func(value string) []byte {
				return formed("", func(doc *pdftest.Doc, page int) ([]int, []int) {
					field := doc.Reserve()
					w := widgetOf(doc, page, kind+appearance(doc, value))
					doc.Set(field, fmt.Sprintf("<< /FT /Tx /T (p) %s /Kids [%d 0 R] >>", flag(on), w))
					return []int{w}, []int{field}
				})
			}
		},
		"a second widget of the name of a password field": func(on bool) func(string) []byte {
			return func(value string) []byte {
				return formed("", func(doc *pdftest.Doc, page int) ([]int, []int) {
					a := doc.Add(fmt.Sprintf("<< /Type /Annot /Subtype /Widget /P %d 0 R /Rect [60 300 500 340] /FT /Tx /T (p) %s >>", page, flag(on)))
					b := widgetOf(doc, page, "/FT /Tx /T (p) "+appearance(doc, value))
					return []int{a, b}, []int{a, b}
				})
			}
		},
		"flags that cannot be read": func(on bool) func(string) []byte {
			return func(value string) []byte {
				return formed("", func(doc *pdftest.Doc, page int) ([]int, []int) {
					flags := "/Ff 0"
					if on {
						flags = fmt.Sprintf("/Ff %d 0 R", doc.Add("(x)"))
					}
					w := widgetOf(doc, page, fmt.Sprintf("/FT /Tx %s /T (p) %s", flags, appearance(doc, value)))
					return []int{w}, []int{w}
				})
			}
		},
		"a value of a field of no known type": func(on bool) func(string) []byte {
			kind := "/FT /Tx"
			if on {
				kind = "/FT /Foo"
			}
			return merged(kind, withAppearance(""), true)
		},
	} {
		t.Run(name, func(t *testing.T) {
			secret, open := shape(true), shape(false)
			if a, b := picture(t, d, secret(first)), picture(t, d, secret(second)); a != b {
				t.Errorf("the pictures differ: %s, %s", a, b)
			}
			if a, b := picture(t, d, open(first)), picture(t, d, open(second)); a == b {
				t.Errorf("without the flag the value is not seen: %s", a)
			}
		})
	}
}

// A page with more widgets than are judged is not drawn.
func TestAPageWhoseWidgetsCannotBeJudgedIsNotDrawn(t *testing.T) {
	d := start(t, driverBin, nil)
	file := formed("", func(doc *pdftest.Doc, page int) ([]int, []int) {
		all := make([]int, 10_001)
		for i := range all {
			all[i] = widgetOf(doc, page, fmt.Sprintf("/FT /Tx /T (f%d)", i))
		}
		all = append(all, widgetOf(doc, page, fmt.Sprintf("/FT /Tx /T (p) /Ff %d /V (hunter2SECRET)", passwordFlag)))
		return all, all
	})
	if got := picture(t, d, file); got != "1:failed-page" {
		t.Errorf("%s", got)
	}
}
