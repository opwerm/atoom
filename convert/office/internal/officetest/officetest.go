// Package officetest is test support: it makes the Office files of the driver's tests, the good ones and the hostile ones, so that
// the tests use no file of a third party. It is also the maker of the conformance kit for each media type of the driver ([Files]).
package officetest

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"fmt"
	"strings"
	"unicode/utf16"

	"atoom.id/convert/conformance"
	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
	"atoom.id/convert/office/internal/read"
)

// Part is one entry of a zip.
type Part struct {
	Name, Body string
	// Stored says that the entry is not packed.
	Stored bool
}

// Zip writes the parts, in their order.
func Zip(parts ...Part) []byte {
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	for _, p := range parts {
		method := zip.Deflate
		if p.Stored {
			method = zip.Store
		}
		f, err := w.CreateHeader(&zip.FileHeader{Name: p.Name, Method: method})
		if err == nil {
			_, err = f.Write([]byte(p.Body))
		}
		if err != nil {
			panic(err) // a buffer takes every write
		}
	}
	if err := w.Close(); err != nil {
		panic(err)
	}
	return b.Bytes()
}

// Esc writes s as the text of an element or the value of an attribute. What XML cannot hold is left out.
func Esc(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == '\t' || r == '\n' || r >= 0x20 && r != 0xfffe && r != 0xffff {
			return r
		}
		return -1
	}, s)
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

const xmlns = ` xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"` +
	` xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"` +
	` xmlns:a="http://schemas.openxmlformats.org/drawingml/2006/main"` +
	` xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main"` +
	` xmlns:x="http://schemas.openxmlformats.org/spreadsheetml/2006/main"` +
	` xmlns:m="http://schemas.openxmlformats.org/officeDocument/2006/math"` +
	` xmlns:mc="http://schemas.openxmlformats.org/markup-compatibility/2006"` +
	` xmlns:v="urn:schemas-microsoft-com:vml"` +
	` xmlns:c="http://schemas.openxmlformats.org/drawingml/2006/chart"` +
	` xmlns:tc="http://schemas.microsoft.com/office/spreadsheetml/2018/threadedcomments"`

// Element writes an XML document whose root is name, with every namespace that the tests use.
func Element(name, attrs, inner string) string {
	return `<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "<" + name + xmlns + attrs + ">" + inner + "</" + name + ">"
}

// Rel is one relationship of a part. A target that starts with "http" is one to outside the package.
type Rel struct{ ID, Kind, Target string }

// Rels writes the relationships of a part.
func Rels(rels ...Rel) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">`)
	for _, r := range rels {
		mode := ""
		if strings.HasPrefix(r.Target, "http") || strings.HasPrefix(r.Target, "file:") {
			mode = ` TargetMode="External"`
		}
		fmt.Fprintf(&b, `<Relationship Id="%s" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/%s" Target="%s"%s/>`,
			r.ID, r.Kind, Esc(r.Target), mode)
	}
	b.WriteString("</Relationships>")
	return b.String()
}

const mainPrefix = "application/vnd.openxmlformats-officedocument."

// The content types of the main parts.
const (
	TypeDocument = mainPrefix + "wordprocessingml.document.main+xml"
	TypeTemplate = mainPrefix + "wordprocessingml.template.main+xml"
	TypeBook     = mainPrefix + "spreadsheetml.sheet.main+xml"
	TypeShow     = mainPrefix + "presentationml.presentation.main+xml"
)

// Package is a package of Office Open XML: its main part, of a content type, and the other parts.
func Package(main, contentType, body string, others ...Part) []byte {
	types := `<?xml version="1.0" encoding="UTF-8"?><Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">` +
		`<Override PartName="/` + main + `" ContentType="` + contentType + `"/></Types>`
	parts := []Part{
		{Name: "[Content_Types].xml", Body: types},
		{Name: "_rels/.rels", Body: Rels(Rel{"rId1", "officeDocument", main})},
		{Name: main, Body: body},
	}
	return Zip(append(parts, others...)...)
}

// Body is the main part of a text document.
func Body(inner string) string { return Element("w:document", "", "<w:body>"+inner+"</w:body>") }

// Para is a paragraph of one run of each of texts.
func Para(texts ...string) string {
	var b strings.Builder
	b.WriteString("<w:p>")
	for _, t := range texts {
		b.WriteString(`<w:r><w:t xml:space="preserve">` + Esc(t) + "</w:t></w:r>")
	}
	b.WriteString("</w:p>")
	return b.String()
}

// Docx is a text document with the body inner, and other parts that the relationships name.
func Docx(inner string, rels []Rel, others ...Part) []byte {
	if len(rels) > 0 {
		others = append(others, Part{Name: "word/_rels/document.xml.rels", Body: Rels(rels...)})
	}
	return Package("word/document.xml", TypeDocument, Body(inner), others...)
}

// Sheet is one sheet of a workbook: its name, its state ("", "hidden"), the XML of its worksheet's children, and relationships.
type Sheet struct {
	Name, State, Inner string
	Rels               []Rel
}

// Row is a row of cells of inline text.
func Row(texts ...string) string {
	var b strings.Builder
	b.WriteString("<x:row>")
	for _, t := range texts {
		b.WriteString(`<x:c t="inlineStr"><x:is><x:t xml:space="preserve">` + Esc(t) + "</x:t></x:is></x:c>")
	}
	b.WriteString("</x:row>")
	return b.String()
}

// Xlsx is a workbook of sheets. shared are the shared strings and styles the XML of the children of the style sheet, "" for none;
// others are further parts.
func Xlsx(sheets []Sheet, shared []string, styles string, others ...Part) []byte {
	var list strings.Builder
	var rels []Rel
	var parts []Part
	for i, s := range sheets {
		id := fmt.Sprintf("rId%d", i+1)
		name := fmt.Sprintf("sheet%d.xml", i+1)
		state := ""
		if s.State != "" {
			state = ` state="` + s.State + `"`
		}
		fmt.Fprintf(&list, `<x:sheet name="%s" sheetId="%d" r:id="%s"%s/>`, Esc(s.Name), i+1, id, state)
		rels = append(rels, Rel{id, "worksheet", "worksheets/" + name})
		parts = append(parts, Part{Name: "xl/worksheets/" + name, Body: Element("x:worksheet", "", s.Inner)})
		if len(s.Rels) > 0 {
			parts = append(parts, Part{Name: "xl/worksheets/_rels/" + name + ".rels", Body: Rels(s.Rels...)})
		}
	}
	if shared != nil {
		var b strings.Builder
		for _, s := range shared {
			b.WriteString(`<x:si><x:t xml:space="preserve">` + Esc(s) + "</x:t></x:si>")
		}
		rels = append(rels, Rel{"rIdS", "sharedStrings", "sharedStrings.xml"})
		parts = append(parts, Part{Name: "xl/sharedStrings.xml", Body: Element("x:sst", "", b.String())})
	}
	if styles != "" {
		rels = append(rels, Rel{"rIdT", "styles", "styles.xml"})
		parts = append(parts, Part{Name: "xl/styles.xml", Body: Element("x:styleSheet", "", styles)})
	}
	parts = append(parts, Part{Name: "xl/_rels/workbook.xml.rels", Body: Rels(rels...)})
	return Package("xl/workbook.xml", TypeBook, Element("x:workbook", "", "<x:sheets>"+list.String()+"</x:sheets>"),
		append(parts, others...)...)
}

// Slide is one slide: the shapes of its tree, whether it is hidden, and relationships.
type Slide struct {
	Shapes string
	Hidden bool
	Rels   []Rel
}

// Shape is a shape with a paragraph for each of texts.
func Shape(texts ...string) string {
	var b strings.Builder
	b.WriteString("<p:sp><p:txBody>")
	for _, t := range texts {
		b.WriteString("<a:p><a:r><a:t>" + Esc(t) + "</a:t></a:r></a:p>")
	}
	b.WriteString("</p:txBody></p:sp>")
	return b.String()
}

// SlideXML is the XML of a slide, or of a page of notes with the root "p:notes".
func SlideXML(root, attrs, shapes string) string {
	return Element(root, attrs, "<p:cSld><p:spTree>"+shapes+"</p:spTree></p:cSld>")
}

// Pptx is a presentation of slides, with other parts.
func Pptx(slides []Slide, others ...Part) []byte {
	var list strings.Builder
	var rels []Rel
	var parts []Part
	for i, s := range slides {
		id := fmt.Sprintf("rId%d", i+1)
		name := fmt.Sprintf("slide%d.xml", i+1)
		fmt.Fprintf(&list, `<p:sldId id="%d" r:id="%s"/>`, 256+i, id)
		rels = append(rels, Rel{id, "slide", "slides/" + name})
		attrs := ""
		if s.Hidden {
			attrs = ` show="0"`
		}
		parts = append(parts, Part{Name: "ppt/slides/" + name, Body: SlideXML("p:sld", attrs, s.Shapes)})
		if len(s.Rels) > 0 {
			parts = append(parts, Part{Name: "ppt/slides/_rels/" + name + ".rels", Body: Rels(s.Rels...)})
		}
	}
	parts = append(parts, Part{Name: "ppt/_rels/presentation.xml.rels", Body: Rels(rels...)})
	return Package("ppt/presentation.xml", TypeShow, Element("p:presentation", "", "<p:sldIdLst>"+list.String()+"</p:sldIdLst>"),
		append(parts, others...)...)
}

const odfns = ` xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0"` +
	` xmlns:text="urn:oasis:names:tc:opendocument:xmlns:text:1.0"` +
	` xmlns:table="urn:oasis:names:tc:opendocument:xmlns:table:1.0"` +
	` xmlns:draw="urn:oasis:names:tc:opendocument:xmlns:drawing:1.0"` +
	` xmlns:style="urn:oasis:names:tc:opendocument:xmlns:style:1.0"` +
	` xmlns:presentation="urn:oasis:names:tc:opendocument:xmlns:presentation:1.0"` +
	` xmlns:dc="http://purl.org/dc/elements/1.1/"`

// ODF is an OpenDocument of a media type: its automatic styles, the content of its body, and other parts.
func ODF(mediaType, styles, body string, others ...Part) []byte {
	kind := "text"
	switch mediaType {
	case read.ODS:
		kind = "spreadsheet"
	case read.ODP:
		kind = "presentation"
	}
	content := `<?xml version="1.0" encoding="UTF-8"?><office:document-content` + odfns + `><office:automatic-styles>` + styles +
		`</office:automatic-styles><office:body><office:` + kind + `>` + body + `</office:` + kind + `></office:body></office:document-content>`
	parts := []Part{{Name: "mimetype", Body: mediaType, Stored: true}, {Name: "content.xml", Body: content}}
	return Zip(append(parts, others...)...)
}

// MasterStyles is the part styles.xml with the content of its master pages.
func MasterStyles(inner string) Part {
	return Part{Name: "styles.xml", Body: `<?xml version="1.0" encoding="UTF-8"?><office:document-styles` + odfns +
		`><office:master-styles><style:master-page style:name="Standard">` + inner + `</style:master-page></office:master-styles></office:document-styles>`}
}

// P is a paragraph of an OpenDocument.
func P(text string) string { return "<text:p>" + Esc(text) + "</text:p>" }

// Table is a table of an OpenDocument with a row of cells for each row.
func Table(name, style string, rows ...[]string) string {
	var b strings.Builder
	fmt.Fprintf(&b, `<table:table table:name="%s" table:style-name="%s">`, Esc(name), style)
	for _, row := range rows {
		b.WriteString("<table:table-row>")
		for _, c := range row {
			b.WriteString(`<table:table-cell office:value-type="string">` + P(c) + "</table:table-cell>")
		}
		b.WriteString("</table:table-row>")
	}
	b.WriteString("</table:table>")
	return b.String()
}

// Page is a slide of a presentation of OpenDocument.
func Page(style, inner string) string {
	return `<draw:page draw:style-name="` + style + `">` + inner + `</draw:page>`
}

// Frame is a text box.
func Frame(inner string) string {
	return "<draw:frame><draw:text-box>" + inner + "</draw:text-box></draw:frame>"
}

// Compound is a compound file whose directory holds a stream of the name, with tail after it: no more of the format than the
// driver looks at.
func Compound(name, tail string) []byte {
	b := make([]byte, 1024)
	copy(b, "\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1")
	entry := b[512:640]
	for i, u := range utf16.Encode([]rune(name)) {
		binary.LittleEndian.PutUint16(entry[2*i:], u)
	}
	binary.LittleEndian.PutUint16(entry[64:], uint16(2*len(utf16.Encode([]rune(name)))+2)) //nolint:gosec // a short name
	entry[66] = 2
	return append(b, tail...)
}

// Encrypted is the file of an encrypted document of the media type, holding marker in the clear.
func Encrypted(mediaType, marker string) []byte {
	if !odf(mediaType) {
		return Compound("EncryptedPackage", marker)
	}
	manifest := `<?xml version="1.0" encoding="UTF-8"?><manifest:manifest xmlns:manifest="urn:oasis:names:tc:opendocument:xmlns:manifest:1.0">` +
		`<manifest:file-entry manifest:full-path="content.xml"><manifest:encryption-data manifest:checksum="` + marker + `"/></manifest:file-entry></manifest:manifest>`
	return Zip(Part{Name: "mimetype", Body: mediaType, Stored: true}, Part{Name: "content.xml", Body: marker, Stored: true},
		Part{Name: "META-INF/manifest.xml", Body: manifest})
}

func odf(mediaType string) bool {
	return mediaType == read.ODT || mediaType == read.ODS || mediaType == read.ODP
}

// Of makes a good file of the media type with one part for each of texts: a sheet, a slide, or for a text document, which has one
// part, the paragraphs of its body.
func Of(mediaType string, texts ...string) []byte {
	switch mediaType {
	case read.DOCX, read.DOTX:
		var b strings.Builder
		for _, t := range texts {
			b.WriteString(Para(t))
		}
		if mediaType == read.DOTX {
			return Package("word/document.xml", TypeTemplate, Body(b.String()))
		}
		return Docx(b.String(), nil)
	case read.XLSX:
		sheets := make([]Sheet, len(texts))
		for i, t := range texts {
			inner := ""
			if t != "" {
				inner = "<x:sheetData>" + Row(t) + "</x:sheetData>"
			}
			sheets[i] = Sheet{Name: fmt.Sprintf("S%d", i+1), Inner: inner}
		}
		return Xlsx(sheets, nil, "")
	case read.PPTX:
		slides := make([]Slide, len(texts))
		for i, t := range texts {
			if t != "" {
				slides[i].Shapes = Shape(t)
			}
		}
		return Pptx(slides)
	case read.ODT:
		var b strings.Builder
		for _, t := range texts {
			b.WriteString(P(t))
		}
		return ODF(mediaType, "", b.String())
	case read.ODS:
		var b strings.Builder
		for i, t := range texts {
			if t == "" {
				b.WriteString(Table(fmt.Sprintf("S%d", i+1), ""))
				continue
			}
			b.WriteString(Table(fmt.Sprintf("S%d", i+1), "", []string{t}))
		}
		return ODF(mediaType, "", b.String())
	case read.ODP:
		var b strings.Builder
		for _, t := range texts {
			inner := ""
			if t != "" {
				inner = Frame(P(t))
			}
			b.WriteString(Page("", inner))
		}
		return ODF(mediaType, "", b.String())
	}
	panic("officetest: no such media type")
}

// Files are the kit's maker of the files of a media type.
func Files(mediaType string) conformance.Files {
	switch mediaType {
	case read.DOCX, read.DOTX, read.ODT:
		return onePart{files{mediaType}}
	}
	return files{mediaType}
}

// AllFiles are the kit's makers of every media type of the driver.
func AllFiles() (all []conformance.Files) {
	for _, mt := range read.MediaTypes() {
		all = append(all, Files(mt))
	}
	return all
}

type files struct{ mediaType string }

// onePart is a text document: it has no parts of its own that a reader could count.
type onePart struct{ files }

func (onePart) OnePart() {}

func (f files) MediaType() string { return f.mediaType }

func (f files) Text(texts []string) (conformance.File, error) {
	file := conformance.File{Data: Of(f.mediaType, texts...)}
	for i := range texts {
		unit := read.UnitBody
		switch f.mediaType {
		case read.XLSX, read.ODS:
			unit = read.UnitSheet
		case read.PPTX, read.ODP:
			unit = read.UnitSlide
		}
		file.Places = append(file.Places, &convertv1alpha1.Piece{Place: &convertv1alpha1.Piece_Section{
			Section: &convertv1alpha1.Section{Unit: unit, Number: uint32(i + 1)},
		}})
	}
	return file, nil
}

func (f files) Blank() ([]byte, error) { return Of(f.mediaType, ""), nil }

// Truncated cuts a good file in the middle: the directory of a zip is at its end, so nothing is left that names a part.
func (f files) Truncated(marker string) ([]byte, error) {
	b := Of(f.mediaType, marker)
	return b[:len(b)/2], nil
}

func (f files) Garbled(marker string) ([]byte, error) {
	return append([]byte("PK\x03\x04"+marker), bytes.Repeat([]byte{0x9c, 0x01, 0x50, 0xf0}, 64)...), nil
}

func (f files) Encrypted(marker string) ([]byte, error) { return Encrypted(f.mediaType, marker), nil }
