// Package pdftest is test support: it makes the PDF files of the driver's tests, the good ones and the hostile ones, so that the
// tests use no file of a third party. It is also the maker of the conformance kit for application/pdf ([Files]).
package pdftest

import (
	"bytes"
	"compress/zlib"
	"fmt"
	"strings"
	"unicode/utf16"

	"atoom.id/convert/conformance"
	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
)

// Doc is a PDF under construction: its objects, numbered from 1.
type Doc struct {
	objects []string
	trailer string
}

// Reserve takes the number of an object that is set later.
func (d *Doc) Reserve() int {
	d.objects = append(d.objects, "null")
	return len(d.objects)
}

// Set gives the object with the number n its body.
func (d *Doc) Set(n int, body string) { d.objects[n-1] = body }

// Add adds an object and returns its number.
func (d *Doc) Add(body string) int {
	n := d.Reserve()
	d.Set(n, body)
	return n
}

// Stream adds a stream with the entries of its dictionary besides Length.
func (d *Doc) Stream(entries, content string) int {
	return d.Add(fmt.Sprintf("<< %s /Length %d >>\nstream\n%s\nendstream", entries, len(content), content))
}

// Trailer adds entries to the trailer.
func (d *Doc) Trailer(entries string) { d.trailer += " " + entries }

// Bytes writes the file, with the object root as its catalog.
func (d *Doc) Bytes(root int) []byte {
	var b bytes.Buffer
	b.WriteString("%PDF-1.7\n")
	offsets := make([]int, len(d.objects))
	for i, o := range d.objects {
		offsets[i] = b.Len()
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, o)
	}
	xref := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(d.objects)+1)
	for _, o := range offsets {
		fmt.Fprintf(&b, "%010d 00000 n \n", o)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root %d 0 R%s >>\nstartxref\n%d\n%%%%EOF\n", len(d.objects)+1, root, d.trailer, xref)
	return b.Bytes()
}

// Deflate is data as a FlateDecode stream holds it.
func Deflate(data []byte) string {
	var b bytes.Buffer
	w, _ := zlib.NewWriterLevel(&b, zlib.BestCompression)
	_, _ = w.Write(data)
	_ = w.Close()
	return b.String()
}

// DeflateRepeated is head, then unit n times, then tail, as a FlateDecode stream holds it, made without holding it whole.
func DeflateRepeated(head, unit string, n int, tail string) string {
	var b bytes.Buffer
	w, _ := zlib.NewWriterLevel(&b, zlib.BestCompression)
	_, _ = w.Write([]byte(head))
	const block = 4096
	many := []byte(strings.Repeat(unit, block))
	for ; n >= block; n -= block {
		_, _ = w.Write(many)
	}
	_, _ = w.Write(many[:n*len(unit)])
	_, _ = w.Write([]byte(tail))
	_ = w.Close()
	return b.String()
}

// Helvetica adds the standard font, for text in ASCII.
func (d *Doc) Helvetica() int {
	return d.Add("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>")
}

// Pages makes the page tree and the catalog of pages, each the content stream of a page (the number of the object), with the
// resources they share. It returns the catalog.
func (d *Doc) Pages(resources string, contents ...int) int {
	tree := d.Reserve()
	kids := make([]string, len(contents))
	for i, c := range contents {
		n := d.Add(fmt.Sprintf("<< /Type /Page /Parent %d 0 R /MediaBox [0 0 612 792] /Contents %d 0 R /Resources %s >>", tree, c, resources))
		kids[i] = fmt.Sprintf("%d 0 R", n)
	}
	d.Set(tree, fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), len(kids)))
	return d.Add(fmt.Sprintf("<< /Type /Catalog /Pages %d 0 R >>", tree))
}

// lineRunes is how many characters a line of a page holds.
const lineRunes = 100

// Text is a file of one page for each text. Every character is mapped to itself by the font's ToUnicode table, so a text may hold
// any character; a long one goes on over several lines.
func Text(texts ...string) []byte {
	var d Doc
	codes := map[rune]int{}
	var runes []rune
	contents := make([]int, len(texts))
	for i, t := range texts {
		var c strings.Builder
		c.WriteString("BT /F1 10 Tf 12 TL 20 770 Td\n")
		for rest := []rune(t); len(rest) > 0; {
			n := min(len(rest), lineRunes)
			// A hyphen at the end of a line is a word broken in two to PDFium, which drops it: no line ends with one.
			for n > 1 && n < len(rest) && rest[n-1] == '-' {
				n--
			}
			c.WriteByte('<')
			for _, r := range rest[:n] {
				code, ok := codes[r]
				if !ok {
					runes = append(runes, r)
					code = len(runes)
					codes[r] = code
				}
				fmt.Fprintf(&c, "%04x", code)
			}
			c.WriteString("> Tj T*\n")
			rest = rest[n:]
		}
		c.WriteString("ET")
		contents[i] = d.Stream("/Filter /FlateDecode", Deflate([]byte(c.String())))
	}

	var cmap strings.Builder
	cmap.WriteString("/CIDInit /ProcSet findresource begin\n12 dict begin\nbegincmap\n/CMapName /atoom def\n/CMapType 2 def\n" +
		"1 begincodespacerange\n<0000> <ffff>\nendcodespacerange\n")
	for first := 0; first < len(runes); first += 100 {
		n := min(100, len(runes)-first)
		fmt.Fprintf(&cmap, "%d beginbfchar\n", n)
		for i := range n {
			fmt.Fprintf(&cmap, "<%04x> <", first+i+1)
			for _, u := range utf16.Encode(runes[first+i : first+i+1]) {
				fmt.Fprintf(&cmap, "%04x", u)
			}
			cmap.WriteString(">\n")
		}
		cmap.WriteString("endbfchar\n")
	}
	cmap.WriteString("endcmap\nCMapName currentdict /CMap defineresource pop\nend\nend")
	unicode := d.Stream("", cmap.String())
	descriptor := d.Add("<< /Type /FontDescriptor /FontName /Atoom /Flags 4 /FontBBox [0 -200 600 800] /ItalicAngle 0 /Ascent 800 " +
		"/Descent -200 /CapHeight 700 /StemV 80 >>")
	descendant := d.Add(fmt.Sprintf("<< /Type /Font /Subtype /CIDFontType2 /BaseFont /Atoom /CIDSystemInfo << /Registry (Adobe) "+
		"/Ordering (Identity) /Supplement 0 >> /FontDescriptor %d 0 R /DW 600 /CIDToGIDMap /Identity >>", descriptor))
	font := d.Add(fmt.Sprintf("<< /Type /Font /Subtype /Type0 /BaseFont /Atoom /Encoding /Identity-H /DescendantFonts [%d 0 R] "+
		"/ToUnicode %d 0 R >>", descendant, unicode))
	return d.Bytes(d.Pages(fmt.Sprintf("<< /Font << /F1 %d 0 R >> >>", font), contents...))
}

// Encrypted is a file that needs a password: the standard security handler with a check value that no password here matches.
func Encrypted(marker string) []byte {
	var d Doc
	content := d.Stream("", "BT ET % "+marker)
	root := d.Pages("<< >>", content)
	encrypt := d.Add("<< /Filter /Standard /V 1 /R 2 /O <" + strings.Repeat("5a", 32) + "> /U <" + strings.Repeat("a5", 32) + "> /P -4 >>")
	d.Trailer(fmt.Sprintf("/Encrypt %d 0 R /ID [<00112233445566778899aabbccddeeff> <00112233445566778899aabbccddeeff>]", encrypt))
	return d.Bytes(root)
}

// PageTreeLoop is a file whose page tree holds itself.
func PageTreeLoop() []byte {
	var d Doc
	tree := d.Reserve()
	d.Set(tree, fmt.Sprintf("<< /Type /Pages /Kids [%d 0 R %d 0 R] /Count 1000000 >>", tree, tree))
	return d.Bytes(d.Add(fmt.Sprintf("<< /Type /Catalog /Pages %d 0 R >>", tree)))
}

// Bomb is a file of one page whose content is size bytes once inflated: a few letters, then blanks.
func Bomb(size int) []byte {
	var d Doc
	font := d.Helvetica()
	content := d.Stream("/Filter /FlateDecode", DeflateRepeated("BT /F1 10 Tf 20 700 Td (bomb) Tj ET\n", " ", size, ""))
	return d.Bytes(d.Pages(fmt.Sprintf("<< /Font << /F1 %d 0 R >> >>", font), content))
}

// Amplified is a file of pages pages, each drawing one string of 1000 letters times times: far more text than the file's size.
func Amplified(pages, times int) []byte {
	var d Doc
	font := d.Helvetica()
	form := d.Stream(fmt.Sprintf("/Type /XObject /Subtype /Form /BBox [0 0 612 792] /Resources << /Font << /F1 %d 0 R >> >>", font),
		"BT /F1 1 Tf 0 0 Td ("+strings.Repeat("amplify ", 125)+") Tj ET")
	var c strings.Builder
	for i := range times {
		fmt.Fprintf(&c, "q 1 0 0 1 %d %d cm /X Do Q\n", i%7, 780-2*(i%380))
	}
	content := d.Stream("/Filter /FlateDecode", Deflate([]byte(c.String())))
	contents := make([]int, pages)
	for i := range contents {
		contents[i] = content
	}
	return d.Bytes(d.Pages(fmt.Sprintf("<< /XObject << /X %d 0 R >> >>", form), contents...))
}

// Endless is a small file that keeps PDFium at work and takes little memory: a form of ops operations that change nothing, drawn
// times times. PDFium reads the form anew each time.
func Endless(ops, times int) []byte {
	var d Doc
	form := d.Stream("/Type /XObject /Subtype /Form /BBox [0 0 612 792] /Resources << >> /Filter /FlateDecode",
		DeflateRepeated("", "q Q\n", ops, ""))
	content := d.Stream("/Filter /FlateDecode", DeflateRepeated("", "/X Do\n", times, ""))
	return d.Bytes(d.Pages(fmt.Sprintf("<< /XObject << /X %d 0 R >> >>", form), content))
}

// ManyForms is a file of forms that draw the next one fan times, depth times over: what PDFium keeps of them grows without end.
func ManyForms(depth, fan int) []byte {
	var d Doc
	next := d.Stream("/Type /XObject /Subtype /Form /BBox [0 0 612 792] /Resources << >>", "0 0 m 1 1 l S")
	for range depth {
		next = d.Stream(fmt.Sprintf("/Type /XObject /Subtype /Form /BBox [0 0 612 792] /Resources << /XObject << /X %d 0 R >> >>", next),
			strings.Repeat("/X Do\n", fan))
	}
	content := d.Stream("", "/X Do")
	return d.Bytes(d.Pages(fmt.Sprintf("<< /XObject << /X %d 0 R >> >>", next), content))
}

// BrokenPage is a file of three pages of which the second is not there.
func BrokenPage() []byte {
	var d Doc
	font := d.Helvetica()
	tree := d.Reserve()
	page := func(word string) int {
		content := d.Stream("", "BT /F1 10 Tf 20 700 Td ("+word+") Tj ET")
		return d.Add(fmt.Sprintf("<< /Type /Page /Parent %d 0 R /MediaBox [0 0 612 792] /Contents %d 0 R /Resources << /Font << /F1 %d 0 R >> >> >>",
			tree, content, font))
	}
	first, third := page("first"), page("third")
	d.Set(tree, fmt.Sprintf("<< /Type /Pages /Kids [%d 0 R 999 0 R %d 0 R] /Count 3 >>", first, third))
	return d.Bytes(d.Add(fmt.Sprintf("<< /Type /Catalog /Pages %d 0 R >>", tree)))
}

// Files makes the conformance kit's files of application/pdf.
func Files() conformance.Drawable { return files{} }

type files struct{}

func (files) MediaType() string { return "application/pdf" }

func (files) Text(texts []string) (conformance.File, error) {
	f := conformance.File{Data: Text(texts...)}
	for i := range texts {
		f.Places = append(f.Places, &convertv1alpha1.Piece{Place: &convertv1alpha1.Piece_Page{Page: uint32(i + 1)}})
	}
	return f, nil
}

func (files) Blank() ([]byte, error) { return Text(""), nil }

// Truncated cuts before the first object is whole: PDFium repairs a lot, and here there is nothing to repair from.
func (files) Truncated(marker string) ([]byte, error) {
	return []byte("%PDF-1.7\n% " + marker + "\n1 0 obj\n<< /Type /Catalog /Pa"), nil
}

func (files) Garbled(marker string) ([]byte, error) {
	junk := make([]byte, 4096)
	x := uint32(2463534242)
	for i := range junk {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		junk[i] = byte(x) //nolint:gosec // the low bits
	}
	return append([]byte("%PDF-1.7\n"+marker+"\n"), junk...), nil
}

func (files) Encrypted(marker string) ([]byte, error) { return Encrypted(marker), nil }
