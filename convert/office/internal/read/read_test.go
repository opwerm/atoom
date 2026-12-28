package read_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"atoom.id/convert/office/internal/officetest"
	"atoom.id/convert/office/internal/read"
)

// Words in several scripts: Dutch, Russian, Arabic (written from right to left) and Chinese.
const (
	dutch   = "Het ijsje smelt één keer"
	russian = "Съешь ещё этих булок"
	arabic  = "مرحبا بالعالم"
	chinese = "快速的棕色狐狸"
)

// show writes an answer as "unit/number[h]:text" for each piece, with the line feeds and tabs seen.
func show(r read.Result) string {
	var out []string
	for _, p := range r.Pieces {
		s := p.GetSection()
		hidden := ""
		if s.GetHidden() {
			hidden = "h"
		}
		out = append(out, fmt.Sprintf("%s%d%s:%s", s.GetUnit(), s.GetNumber(), hidden, p.GetText()))
	}
	return strings.Join(out, " | ")
}

func check(t *testing.T, data []byte, want string, unread bool) {
	t.Helper()
	r, err := read.File(data, read.DefaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	if got := show(r); got != want {
		t.Errorf("got  %q\nwant %q", got, want)
	}
	if r.Unread != unread || r.Cut {
		t.Errorf("unread %v (want %v), cut %v", r.Unread, unread, r.Cut)
	}
}

func refuses(t *testing.T, data []byte, limits read.Limits, want error) {
	t.Helper()
	r, err := read.File(data, limits)
	if !errors.Is(err, want) {
		t.Errorf("error %v (%d pieces), want %v", err, len(r.Pieces), want)
	}
}

func TestScripts(t *testing.T) {
	for _, mt := range read.MediaTypes() {
		t.Run(mt[strings.LastIndexByte(mt, '.')+1:], func(t *testing.T) {
			for _, text := range []string{dutch, russian, arabic, chinese} {
				r, err := read.File(officetest.Of(mt, text), read.DefaultLimits())
				if err != nil {
					t.Fatal(err)
				}
				if len(r.Pieces) != 1 || !strings.Contains(r.Pieces[0].GetText(), text) {
					t.Errorf("got %q, want %q", show(r), text)
				}
			}
		})
	}
}

func TestDocument(t *testing.T) {
	body := `<w:p><w:pPr><w:pStyle w:val="Heading1"/><w:tabs><w:tab w:val="left" w:pos="100"/></w:tabs></w:pPr><w:r><w:t>` + dutch + `</w:t></w:r></w:p>` +
		`<w:p><w:pPr><w:numPr><w:ilvl w:val="0"/></w:numPr></w:pPr><w:r><w:t>item</w:t></w:r><w:r><w:tab/><w:t>one</w:t><w:br/><w:t>two</w:t></w:r></w:p>` +
		`<w:tbl><w:tr><w:tc>` + officetest.Para("a1") + `</w:tc><w:tc>` + officetest.Para("b1") + officetest.Para("more") + `</w:tc></w:tr>` +
		`<w:tr><w:tc><w:p/></w:tc><w:tc>` + officetest.Para(russian) + `</w:tc></w:tr></w:tbl>` +
		// Tracked changes: what was put in is text, what was taken out is not.
		`<w:p><w:ins><w:r><w:t>kept </w:t></w:r></w:ins><w:del><w:r><w:delText>gone</w:delText><w:t>gone too</w:t></w:r></w:del>` +
		`<w:moveFrom><w:r><w:t>moved</w:t></w:r></w:moveFrom><w:r><w:instrText>PAGE</w:instrText><w:t>end</w:t></w:r></w:p>` +
		// A text box, written twice for older programs, is read once.
		`<w:p><w:r><mc:AlternateContent><mc:Choice Requires="wps"><w:drawing><w:txbxContent>` + officetest.Para(chinese) +
		`</w:txbxContent></w:drawing></mc:Choice><mc:Fallback><w:pict><v:textbox><w:txbxContent>` + officetest.Para(chinese) +
		`</w:txbxContent></v:textbox></w:pict></mc:Fallback></mc:AlternateContent></w:r></w:p>` +
		`<w:p><m:oMath><m:r><m:t>x=1</m:t></m:r></m:oMath></w:p>`
	note := func(root, one, inner string) string {
		return officetest.Element("w:"+root, "", `<w:`+one+` w:type="separator">`+officetest.Para("line")+`</w:`+one+`><w:`+one+`>`+inner+`</w:`+one+`>`)
	}
	data := officetest.Docx(body, []officetest.Rel{
		{ID: "h1", Kind: "header", Target: "header1.xml"},
		{ID: "h2", Kind: "header", Target: "header2.xml"},
		{ID: "h3", Kind: "header", Target: "header3.xml"},
		{ID: "f1", Kind: "footer", Target: "footer1.xml"},
		{ID: "n", Kind: "footnotes", Target: "footnotes.xml"},
		{ID: "e", Kind: "endnotes", Target: "endnotes.xml"},
		{ID: "c", Kind: "comments", Target: "comments.xml"},
		{ID: "l", Kind: "hyperlink", Target: "http://example.invalid/never"},
	},
		officetest.Part{Name: "word/header1.xml", Body: officetest.Element("w:hdr", "", officetest.Para("Head"))},
		officetest.Part{Name: "word/header2.xml", Body: officetest.Element("w:hdr", "", officetest.Para("Head"))},
		officetest.Part{Name: "word/header3.xml", Body: officetest.Element("w:hdr", "", officetest.Para(arabic))},
		officetest.Part{Name: "word/footer1.xml", Body: officetest.Element("w:ftr", "", officetest.Para("Foot"))},
		officetest.Part{Name: "word/footnotes.xml", Body: note("footnotes", "footnote", officetest.Para("foot note"))},
		officetest.Part{Name: "word/endnotes.xml", Body: note("endnotes", "endnote", officetest.Para("end note"))},
		officetest.Part{Name: "word/comments.xml", Body: officetest.Element("w:comments", "", `<w:comment w:author="who">`+officetest.Para("remark")+`</w:comment>`)},
	)
	want := "header1:Head\n" + arabic + " | body1:" + dutch + "\nitem\tone\ntwo\na1\tb1 more\n\t" + russian + "\nkept end\n" + chinese + "\nx=1" +
		" | footer1:Foot | notes1:foot note\nend note | comments1:remark"
	check(t, data, want, false)
}

func TestPictureIsSaid(t *testing.T) {
	picture := `<w:p><w:r><w:drawing><a:blip r:embed="rId9"/></w:drawing></w:r></w:p>`
	check(t, officetest.Docx(picture+officetest.Para("text"), nil), "body1:text", true)
	check(t, officetest.Docx(picture, nil), "", true)
	check(t, officetest.Pptx([]officetest.Slide{{Shapes: `<p:pic><p:blipFill><a:blip/></p:blipFill></p:pic>`}}), "", true)
	check(t, officetest.ODF(read.ODT, "", `<text:p><draw:frame><draw:image/></draw:frame>seen</text:p>`), "body1:seen", true)
}

func TestWorkbook(t *testing.T) {
	styles := `<x:numFmts><x:numFmt numFmtId="164" formatCode="dd/mm/yyyy\ hh:mm"/><x:numFmt numFmtId="165" formatCode="#,##0.00 &quot;days&quot;"/></x:numFmts>` +
		`<x:cellStyleXfs><x:xf numFmtId="14"/></x:cellStyleXfs>` +
		`<x:cellXfs><x:xf numFmtId="0"/><x:xf numFmtId="14"/><x:xf numFmtId="164"/><x:xf numFmtId="165"/><x:xf numFmtId="20"/><x:xf numFmtId="46"/></x:cellXfs>`
	first := `<x:sheetData>` +
		`<x:row><x:c t="s"><x:v>0</x:v></x:c><x:c t="s"><x:v>1</x:v></x:c></x:row>` +
		`<x:row><x:c s="1"><x:v>46384</x:v></x:c><x:c s="2"><x:v>46384.5</x:v></x:c><x:c s="3"><x:v>46384</x:v></x:c>` +
		`<x:c s="4"><x:v>0.75</x:v></x:c><x:c s="5"><x:v>1.5</x:v></x:c></x:row>` +
		// A formula gives its stored result and nothing else.
		`<x:row><x:c><x:f>SUM(SECRET1:SECRET2)</x:f><x:v>42</x:v></x:c><x:c t="str"><x:f>UPPER(A1)</x:f><x:v>RESULT</x:v></x:c>` +
		`<x:c t="b"><x:v>1</x:v></x:c><x:c t="e"><x:v>#DIV/0!</x:v></x:c><x:c s="1"/></x:row>` +
		`</x:sheetData><x:headerFooter><x:oddHeader>&amp;L&amp;"Arial,Bold"&amp;12Report &amp;&amp; more&amp;RPage &amp;P</x:oddHeader>` +
		`<x:evenHeader>&amp;L&amp;"Arial,Bold"&amp;12Report &amp;&amp; more&amp;RPage &amp;P</x:evenHeader></x:headerFooter>`
	data := officetest.Xlsx([]officetest.Sheet{
		{Name: "Cijfers", Inner: first, Rels: []officetest.Rel{{ID: "c", Kind: "comments", Target: "../comments1.xml"}, {ID: "d", Kind: "drawing", Target: "../drawings/drawing1.xml"}}},
		{Name: "Скрытый", State: "hidden", Inner: "<x:sheetData>" + officetest.Row(chinese, "", arabic) + "</x:sheetData>"},
		{Name: "Empty", Inner: "<x:sheetData/>"},
		{Name: "Deep", State: "veryHidden", Inner: "<x:sheetData>" + officetest.Row("secret") + "</x:sheetData>",
			Rels: []officetest.Rel{{ID: "t", Kind: "threadedComment", Target: "../threaded.xml"}, {ID: "c", Kind: "comments", Target: "../comments2.xml"}}},
	}, []string{dutch, russian}, styles,
		officetest.Part{Name: "xl/comments1.xml", Body: officetest.Element("x:comments", "",
			`<x:authors><x:author>who</x:author></x:authors><x:commentList><x:comment ref="A1"><x:text><x:r><x:t>note on </x:t></x:r><x:r><x:t>a1</x:t></x:r></x:text></x:comment></x:commentList>`)},
		officetest.Part{Name: "xl/drawings/drawing1.xml", Body: officetest.Element("x:wsDr", "", `<a:p><a:r><a:t>in a box</a:t></a:r></a:p>`)},
		officetest.Part{Name: "xl/threaded.xml", Body: officetest.Element("tc:ThreadedComments", "", `<tc:threadedComment><tc:text>thread</tc:text></tc:threadedComment>`)},
		officetest.Part{Name: "xl/comments2.xml", Body: officetest.Element("x:comments", "", `<x:commentList><x:comment><x:text><x:t>thread for old programs</x:t></x:text></x:comment></x:commentList>`)},
	)
	want := "sheet1:Cijfers\n" + dutch + "\t" + russian + "\n2026-12-28\t2026-12-28 12:00:00\t46384\t18:00:00\t36:00:00\n42\tRESULT\tTRUE\t#DIV/0!\nin a box" +
		" | comments1:note on a1 | sheet2h:Скрытый\n" + chinese + "\t" + arabic +
		" | sheet4h:Deep\nsecret | comments4h:thread | header1:Report & more\nPage"
	check(t, data, want, false)
}

func TestWorkbookDates1904(t *testing.T) {
	data := officetest.Xlsx([]officetest.Sheet{{Name: "a", Inner: `<x:sheetData><x:row><x:c s="0"><x:v>0</x:v></x:c></x:row></x:sheetData>`}}, nil,
		`<x:cellXfs><x:xf numFmtId="14"/></x:cellXfs>`)
	check(t, data, "sheet1:a\n1899-12-31", false)
}

func TestFormulaWithoutResult(t *testing.T) {
	data := officetest.Xlsx([]officetest.Sheet{{Name: "a", Inner: `<x:sheetData><x:row><x:c><x:f>1+1</x:f></x:c></x:row></x:sheetData>`}}, nil, "")
	check(t, data, "", true)
}

func TestPresentation(t *testing.T) {
	notes := officetest.SlideXML("p:notes", "",
		`<p:sp><p:nvSpPr><p:nvPr><p:ph type="sldNum"/></p:nvPr></p:nvSpPr><p:txBody><a:p><a:fld type="slidenum"><a:t>1</a:t></a:fld></a:p></p:txBody></p:sp>`+
			officetest.Shape("say this"))
	table := `<p:graphicFrame><a:graphic><a:graphicData><a:tbl><a:tr><a:tc><a:txBody><a:p><a:r><a:t>a1</a:t></a:r></a:p></a:txBody></a:tc>` +
		`<a:tc><a:txBody><a:p><a:r><a:t>b1</a:t></a:r></a:p></a:txBody></a:tc></a:tr></a:tbl></a:graphicData></a:graphic></p:graphicFrame>`
	data := officetest.Pptx([]officetest.Slide{
		{Shapes: officetest.Shape(dutch, russian) + table, Rels: []officetest.Rel{
			{ID: "n", Kind: "notesSlide", Target: "../notesSlides/notes1.xml"}, {ID: "c", Kind: "comments", Target: "../comments/c1.xml"},
			{ID: "l", Kind: "slideLayout", Target: "../slideLayouts/never.xml"},
		}},
		{Shapes: officetest.Shape(chinese), Hidden: true},
		{Shapes: officetest.Shape(arabic)},
	},
		officetest.Part{Name: "ppt/notesSlides/notes1.xml", Body: notes},
		officetest.Part{Name: "ppt/comments/c1.xml", Body: officetest.Element("p:cmLst", "", `<p:cm><p:text>old remark</p:text></p:cm>`)},
	)
	check(t, data, "slide1:"+dutch+"\n"+russian+"\na1\tb1 | notes1:say this | comments1:old remark | slide2h:"+chinese+" | slide3:"+arabic, false)
}

// The slides come in the order of the presentation, not of their names.
func TestOrderOfSlides(t *testing.T) {
	data := officetest.Package("ppt/presentation.xml", officetest.TypeShow,
		officetest.Element("p:presentation", "", `<p:sldIdLst><p:sldId id="1" r:id="b"/><p:sldId id="2" r:id="a"/></p:sldIdLst>`),
		officetest.Part{Name: "ppt/_rels/presentation.xml.rels", Body: officetest.Rels(officetest.Rel{ID: "a", Kind: "slide", Target: "slides/slide1.xml"}, officetest.Rel{ID: "b", Kind: "slide", Target: "slides/slide2.xml"})},
		officetest.Part{Name: "ppt/slides/slide1.xml", Body: officetest.SlideXML("p:sld", "", officetest.Shape("one"))},
		officetest.Part{Name: "ppt/slides/slide2.xml", Body: officetest.SlideXML("p:sld", "", officetest.Shape("two"))},
	)
	check(t, data, "slide1:two | slide2:one", false)
}

func TestTextDocumentODF(t *testing.T) {
	body := `<text:tracked-changes><text:changed-region><text:deletion>` + officetest.P("gone") + `</text:deletion></text:changed-region></text:tracked-changes>` +
		`<text:h text:outline-level="1">` + dutch + `</text:h>` +
		`<text:list><text:list-item>` + officetest.P(russian) + `</text:list-item></text:list>` +
		`<text:p>a<text:s text:c="2"/>b<text:tab/>c<text:line-break/>d<text:span> <text:change-start/>new<text:change-end/></text:span>` +
		`<text:note><text:note-citation>1</text:note-citation><text:note-body>` + officetest.P("foot note") + `</text:note-body></text:note>` +
		`<office:annotation><dc:creator>who</dc:creator><dc:date>2026-01-01</dc:date>` + officetest.P("remark") + `</office:annotation> after</text:p>` +
		officetest.Table("t", "", []string{"a1", "b1"}, []string{"", arabic}) +
		`<text:p>` + officetest.Frame(officetest.P(chinese)) + `</text:p>`
	master := officetest.MasterStyles(`<style:header>` + officetest.P("Head") + `</style:header><style:header-left>` + officetest.P("Head") +
		`</style:header-left><style:footer><text:p>Foot <text:page-number>7</text:page-number></text:p></style:footer>` + officetest.Frame(officetest.P("design")))
	want := "header1:Head | body1:" + dutch + "\n" + russian + "\na  b\tc\nd new after\na1\tb1\n\t" + arabic + "\n" + chinese +
		" | footer1:Foot  | notes1:foot note | comments1:remark"
	check(t, officetest.ODF(read.ODT, "", body, master), want, false)
}

func TestSpreadsheetODF(t *testing.T) {
	styles := `<style:style style:name="ta2"><style:table-properties table:display="false"/></style:style>`
	body := `<table:table table:name="Een"><table:table-row>` +
		`<table:table-cell office:value-type="date" office:date-value="2026-12-28T10:30:00"><text:p>28/12/26</text:p></table:table-cell>` +
		`<table:table-cell office:value-type="float" office:value="3" table:formula="of:=1+2"><text:p>3</text:p></table:table-cell>` +
		`<table:table-cell table:number-columns-repeated="2" office:value-type="string"><text:p>twice</text:p></table:table-cell>` +
		`<table:table-cell table:number-columns-repeated="16000"/>` +
		`<table:table-cell office:value-type="string"><office:annotation>` + officetest.P("remark") + `</office:annotation><text:p>` + russian + `</text:p></table:table-cell>` +
		`</table:table-row><table:table-row table:number-rows-repeated="1048000"><table:table-cell/></table:table-row>` +
		`<table:table-row table:number-rows-repeated="2"><table:table-cell office:value-type="string"><text:p>row</text:p></table:table-cell></table:table-row>` +
		`</table:table>` + officetest.Table("Verborgen", "ta2", []string{chinese})
	want := "sheet1:Een\n2026-12-28 10:30:00\t3\ttwice\ttwice\t" + russian + "\nrow\nrow | comments1:remark | sheet2h:Verborgen\n" + chinese
	check(t, officetest.ODF(read.ODS, styles, body), want, false)
}

func TestPresentationODF(t *testing.T) {
	styles := `<style:style style:name="dp2"><style:drawing-page-properties presentation:visibility="hidden"/></style:style>`
	body := officetest.Page("", officetest.Frame(officetest.P(dutch))+`<office:annotation>`+officetest.P("remark")+`</office:annotation>`+
		`<presentation:notes><draw:page-thumbnail/>`+officetest.Frame(officetest.P("say this"))+`</presentation:notes>`) +
		officetest.Page("dp2", officetest.Frame(officetest.P(chinese)))
	check(t, officetest.ODF(read.ODP, styles, body), "slide1:"+dutch+" | notes1:say this | comments1:remark | slide2h:"+chinese, false)
}

func TestKinds(t *testing.T) {
	limits := read.DefaultLimits()
	for name, data := range map[string][]byte{
		"nothing":               nil,
		"a picture":             []byte("\x89PNG\r\n\x1a\n rest"),
		"rtf":                   []byte(`{\rtf1 text}`),
		"an old document":       officetest.Compound("WordDocument", ""),
		"any zip":               officetest.Zip(officetest.Part{Name: "a.txt", Body: "a"}),
		"a macro document":      officetest.Package("word/document.xml", "application/vnd.ms-word.document.macroEnabled.main+xml", officetest.Body("")),
		"a template of a sheet": officetest.ODF("application/vnd.oasis.opendocument.spreadsheet-template", "", ""),
	} {
		t.Run(name, func(t *testing.T) { refuses(t, data, limits, read.ErrKind) })
	}
}

func TestEncrypted(t *testing.T) {
	for _, mt := range read.MediaTypes() {
		refuses(t, officetest.Encrypted(mt, "marker"), read.DefaultLimits(), read.ErrEncrypted)
	}
	wholly := officetest.Zip(officetest.Part{Name: "mimetype", Body: read.ODT, Stored: true}, officetest.Part{Name: "encrypted-package", Body: "x"})
	refuses(t, wholly, read.DefaultLimits(), read.ErrEncrypted)
	flagged := officetest.Of(read.DOCX, "a")
	// The bit of encryption in the first entry of the central directory.
	flagged[strings.Index(string(flagged), "PK\x01\x02")+8] |= 1
	refuses(t, flagged, read.DefaultLimits(), read.ErrEncrypted)
}

func TestBroken(t *testing.T) {
	limits := read.DefaultLimits()
	good := officetest.Of(read.DOCX, "a")
	doc := func(body string) []byte {
		return officetest.Package("word/document.xml", officetest.TypeDocument, body)
	}
	rels := func(target string) []byte {
		return officetest.Docx(officetest.Para("a"), []officetest.Rel{{ID: "h", Kind: "header", Target: target}})
	}
	// Two entries of the directory that name the same bytes.
	overlap := officetest.Zip(officetest.Part{Name: "a", Body: "aaaa", Stored: true}, officetest.Part{Name: "b", Body: "bbbb", Stored: true})
	second := strings.LastIndex(string(overlap), "PK\x01\x02")
	clear(overlap[second+42 : second+46]) // the offset of the local header: that of the first
	for name, data := range map[string][]byte{
		"cut short":            good[:len(good)-10],
		"a doubled entry":      officetest.Zip(officetest.Part{Name: "a", Body: "1"}, officetest.Part{Name: "a", Body: "2"}),
		"doubled by case":      officetest.Zip(officetest.Part{Name: "a", Body: "1"}, officetest.Part{Name: "A", Body: "2"}),
		"overlapping entries":  overlap,
		"a document type":      doc(`<?xml version="1.0"?><!DOCTYPE d [<!ENTITY a "aaaa">]><d>&a;</d>`),
		"an external entity":   doc(`<?xml version="1.0"?><!DOCTYPE d SYSTEM "http://example.invalid/d.dtd"><d/>`),
		"an unknown entity":    doc(officetest.Body(`<w:p><w:r><w:t>&unknown;</w:t></w:r></w:p>`)),
		"another charset":      doc(`<?xml version="1.0" encoding="windows-1251"?><a/>`),
		"not XML":              doc(`<a><b></a>`),
		"unclosed":             doc(`<a>`),
		"a target outside":     rels("../../etc/passwd"),
		"a target outside too": rels("/../x"),
		"a target that is not": rels("header9.xml"),
		"no main part":         officetest.Zip(officetest.Part{Name: "[Content_Types].xml", Body: "<Types/>"}, officetest.Part{Name: "_rels/.rels", Body: officetest.Rels()}),
		"no shared string": officetest.Xlsx([]officetest.Sheet{{Name: "a", Inner: `<x:sheetData><x:row><x:c t="s"><x:v>5</x:v></x:c></x:row></x:sheetData>`}},
			[]string{"one"}, ""),
	} {
		t.Run(name, func(t *testing.T) { refuses(t, data, limits, read.ErrBroken) })
	}
}

// A target that names a file of the machine or an address is outside the package: nothing opens it.
func TestOutsideIsNotOpened(t *testing.T) {
	data := officetest.Docx(officetest.Para("a"), []officetest.Rel{{ID: "h", Kind: "header", Target: "file:///etc/hostname"}, {ID: "f", Kind: "footer", Target: "http://example.invalid/f.xml"}})
	check(t, data, "body1:a", false)
}

func TestLimits(t *testing.T) {
	deep := officetest.Docx(strings.Repeat("<w:sdt>", 300)+strings.Repeat("</w:sdt>", 300), nil)
	many := officetest.Docx(strings.Repeat("<w:p/>", 5000), nil)
	attributes := officetest.Docx(strings.Repeat(`<w:p a="1" b="2" c="3" d="4"/>`, 2000), nil)
	// One run of text far longer than a token may be: nothing of it is held whole.
	token := officetest.Docx(officetest.Para(strings.Repeat("abcdefg ", 8000)), nil)
	// Spaces pack to almost nothing.
	bomb := officetest.Docx(officetest.Para("a")+strings.Repeat(" ", 4<<20), nil)
	var entries []officetest.Part
	for i := range 60 {
		entries = append(entries, officetest.Part{Name: fmt.Sprintf("x/%d", i)})
	}
	crowd := officetest.Docx(officetest.Para("a"), nil, entries...)
	for name, tc := range map[string]struct {
		data []byte
		set  func(*read.Limits)
	}{
		"depth":       {deep, func(*read.Limits) {}},
		"elements":    {many, func(l *read.Limits) { l.Elements = 1000 }},
		"attributes":  {attributes, func(l *read.Limits) { l.Attributes = 1000 }},
		"a token":     {token, func(l *read.Limits) { l.TokenBytes = 4096 }},
		"one part":    {token, func(l *read.Limits) { l.PartBytes = 10_000 }},
		"all parts":   {token, func(l *read.Limits) { l.TotalBytes = 10_000 }},
		"the ratio":   {bomb, func(l *read.Limits) { l.RatioFree = 1 << 20 }},
		"the entries": {crowd, func(l *read.Limits) { l.Entries = 50 }},
	} {
		t.Run(name, func(t *testing.T) {
			l := read.DefaultLimits()
			tc.set(&l)
			refuses(t, tc.data, l, read.ErrBound)
		})
	}
}

// The limits count what is read, not what the zip says of itself.
func TestClaimedSizes(t *testing.T) {
	data := officetest.Docx(officetest.Para(strings.Repeat("abcdefg ", 8000)), nil)
	// The unpacked size of every entry, in the central directory, says that it is 1 byte.
	for at := 0; ; {
		i := strings.Index(string(data[at:]), "PK\x01\x02")
		if i < 0 {
			break
		}
		at += i
		copy(data[at+24:at+28], []byte{1, 0, 0, 0})
		at += 4
	}
	refuses(t, data, read.DefaultLimits(), read.ErrBroken)
}

func TestTextLimit(t *testing.T) {
	shared := []string{strings.Repeat("й", 1000)}
	cells := strings.Repeat(`<x:row><x:c t="s"><x:v>0</x:v></x:c></x:row>`, 100_000)
	// A text that many cells name is not held more often than the answer takes it.
	data := officetest.Xlsx([]officetest.Sheet{{Name: "a", Inner: "<x:sheetData>" + cells + "</x:sheetData>"}}, shared, "")
	for _, mt := range read.MediaTypes() {
		for name, data := range map[string][]byte{"parts": officetest.Of(mt, strings.Repeat("абв ", 500), strings.Repeat("где ", 500)), "shared": data} {
			l := read.DefaultLimits()
			l.TextBytes = 1500
			r, err := read.File(data, l)
			if err != nil {
				t.Fatalf("%s %s: %v", mt, name, err)
			}
			total := 0
			for _, p := range r.Pieces {
				total += len(p.GetText())
			}
			if !r.Cut || total < 750 || total > 1500 {
				t.Errorf("%s %s: %d bytes, cut %v", mt, name, total, r.Cut)
			}
		}
	}
}
