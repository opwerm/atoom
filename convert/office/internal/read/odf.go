package read

import (
	"errors"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode"

	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
)

// The media types of an OpenDocument as its part "mimetype" holds them.
func odfType(s string) bool { return s == ODT || s == ODS || s == ODP }

// maxRepeat is the most times a repeated cell or row with text is written. An empty one is never written, however often.
const maxRepeat = 1000

// odf reads an OpenDocument.
func (p *pkg) odf(o *out) error {
	r, err := p.part("mimetype")
	if err != nil {
		return err
	}
	kind, err := io.ReadAll(io.LimitReader(r, 100))
	r.Close()
	if err != nil {
		return err
	}
	if !odfType(string(kind)) {
		return ErrKind
	}
	encrypted := p.has("encrypted-package")
	if p.has("META-INF/manifest.xml") {
		err = p.walk("META-INF/manifest.xml", handler{start: func(e element) (bool, error) {
			encrypted = encrypted || e.tag == "manifest:encryption-data"
			return false, nil
		}})
		if err != nil {
			return err
		}
	}
	if encrypted {
		return ErrEncrypted
	}
	d := &odfDoc{o: o, kind: string(kind), hiddenStyles: map[string]bool{}, used: map[string]bool{"Standard": true}}
	if err := d.content(p); err != nil {
		return err
	}
	if !p.has("styles.xml") {
		return nil
	}
	return p.masters(o, d.used, d.kind == ODT)
}

// masters reads the headers and footers of the master pages that the content uses, each text once. The rest of a master page is not
// read: it is what every slide of a design shows. The headers go before the content; the footers of a text document go after its
// body, as those of the other kind of text document do, and else after everything.
func (p *pkg) masters(o *out, used map[string]bool, isText bool) error {
	headers, footers := o.distinct(UnitHeader), o.distinct(UnitFooter)
	content := o.pieces
	o.pieces = nil
	defer func() {
		headers.t.done()
		head := o.pieces
		o.pieces = nil
		footers.t.done()
		foot := o.pieces
		at := len(content)
		if isText {
			if i := slices.IndexFunc(content, func(p *convertv1alpha1.Piece) bool { return p.GetSection().GetUnit() != UnitBody }); i >= 0 {
				at = i
			}
		}
		o.pieces = slices.Concat(head, content[:at], foot, content[at:])
	}()
	var (
		in    *distinct // the header or footer that is open
		block *text
		d     = &odfDoc{o: o, kind: ODT, hiddenStyles: map[string]bool{}}
		h     = d.handler()
		// wanted says that the master page that is open is used.
		wanted bool
	)
	start, end, chars := h.start, h.end, h.chars
	return p.walk("styles.xml", handler{
		start: func(e element) (bool, error) {
			if in != nil {
				switch e.tag {
				// The fields that a page fills in when it is shown.
				case "text:date", "text:time", "text:title", "text:sheet-name", "text:file-name", "text:chapter", "text:author-name":
					return true, nil
				}
				return start(e)
			}
			if e.tag == "style:master-page" {
				wanted = used[e.attr("style:name")]
				return false, nil
			}
			if !wanted || e.attr("style:display") == "false" {
				return false, nil
			}
			switch e.tag {
			case "style:header", "style:header-left", "style:header-first":
				in = headers
			case "style:footer", "style:footer-left", "style:footer-first":
				in = footers
			default:
				return false, nil
			}
			block = (&out{left: o.left}).text(in.t.unit, 1)
			d.at, d.para = block, 0
			return false, nil
		},
		end: func(tag string) error {
			if in == nil {
				return nil
			}
			switch tag {
			case "style:header", "style:header-left", "style:header-first", "style:footer", "style:footer-left", "style:footer-first":
				v := block.b.String()
				o.cut = o.cut || block.o.cut
				target := in
				in = nil
				// What is left around the fields, such as brackets, is no text.
				if !strings.ContainsFunc(v, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) {
					return nil
				}
				return target.block(func(t *text) error { return t.add(v) })
			}
			return end(tag)
		},
		chars: func(c []byte) error {
			if in == nil {
				return nil
			}
			return chars(c)
		},
	})
}

// odfDoc is the reading of the content of an OpenDocument. The text goes to one piece at a time; a comment, a footnote and the
// notes of a slide go to a piece of their own and the reading comes back.
type odfDoc struct {
	o    *out
	kind string
	at   *text
	// para counts the paragraphs that are open: the characters inside one are text.
	para int
	// back are the places to come back to after a comment or a note.
	back []odfPlace

	body, notes, comments *text
	// The slide or sheet at hand.
	number       int
	hidden       bool
	hiddenStyles map[string]bool
	style        string
	// used are the master pages that the content names.
	used map[string]bool

	// cells are the cells of the tables that are open.
	cells  []int
	inCell int
	// rows are the rows of a spreadsheet's sheet that are open, and cell its cell.
	row  *odfRow
	cell *odfCell
}

type odfPlace struct {
	at           *text
	para, inCell int
}

type odfRow struct {
	sheet  *text
	text   *text
	repeat int
	cells  int
}

type odfCell struct {
	text   *text
	repeat int
	// value is what the cell stores, for a cell that shows nothing of it.
	value, date string
	formula     bool
}

func repeatOf(e element, name string) int {
	n, err := strconv.Atoi(e.attr(name))
	if err != nil || n < 1 {
		return 1
	}
	return n
}

func (d *odfDoc) content(p *pkg) error {
	switch d.kind {
	case ODT:
		d.body = d.o.text(UnitBody, 1)
		d.at = d.body
	}
	d.notes, d.comments = d.o.text(UnitNotes, 1), d.o.text(UnitComments, 1)
	err := p.walk("content.xml", d.handler())
	if errors.Is(err, errCut) && d.row != nil {
		d.flushRow()
	}
	// Whatever stopped the reading, what was read is kept, in the order of a text document.
	if d.body != nil {
		d.body.done()
	}
	if d.row != nil {
		d.row.sheet.done()
	} else if d.at != nil && (d.kind == ODS || d.kind == ODP) {
		d.at.done()
	}
	d.notes.done()
	d.comments.done()
	return err
}

// aside turns the reading to another piece until back.
func (d *odfDoc) aside(to *text) {
	d.back = append(d.back, odfPlace{d.at, d.para, d.inCell})
	to.line()
	d.at, d.para, d.inCell = to, 0, 0
}

func (d *odfDoc) goBack() {
	if n := len(d.back); n > 0 {
		at := d.back[n-1]
		d.back = d.back[:n-1]
		d.at, d.para, d.inCell = at.at, at.para, at.inCell
	}
}

// br ends a paragraph or a row: inside a cell it only keeps two words apart.
func (d *odfDoc) br() {
	if d.at == nil {
		return
	}
	if d.inCell > 0 || d.cell != nil && d.at == d.cell.text {
		d.at.space()
	} else {
		d.at.line()
	}
}

func (d *odfDoc) add(s string) error {
	if d.at == nil {
		return nil
	}
	return d.at.add(s)
}

func (d *odfDoc) handler() handler {
	return handler{start: d.start, end: d.end, chars: d.chars}
}

func (d *odfDoc) chars(c []byte) error {
	if d.para == 0 {
		return nil
	}
	return d.add(strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		return r
	}, string(c)))
}

func (d *odfDoc) start(e element) (bool, error) {
	for _, name := range []string{"style:master-page-name", "draw:master-page-name"} {
		if v := e.attr(name); v != "" && len(d.used) < maxStyles {
			d.used[v] = true
		}
	}
	switch e.tag {
	// What a tracked change took out, the fields that are filled in at showing, the controls of forms and the descriptions of
	// drawings are not text of the file.
	case "text:tracked-changes", "table:tracked-changes", "office:forms", "text:page-number", "text:page-count", "svg:title",
		"svg:desc", "text:note-citation", "dc:creator", "dc:date", "?:creator", "?:date", "draw:page-thumbnail":
		return true, nil
	case "draw:image", "draw:object", "draw:object-ole", "draw:plugin", "draw:applet", "draw:floating-frame":
		d.o.unread = true
		return true, nil
	case "style:style":
		d.style = e.attr("style:name")
	case "style:table-properties":
		if e.attr("table:display") == "false" && len(d.hiddenStyles) < maxStyles {
			d.hiddenStyles["table/"+d.style] = true
		}
	case "style:drawing-page-properties":
		if e.attr("presentation:visibility") == "hidden" && len(d.hiddenStyles) < maxStyles {
			d.hiddenStyles["page/"+d.style] = true
		}
	case "text:p", "text:h":
		d.para++
	case "text:s":
		if d.para > 0 {
			return false, d.add(strings.Repeat(" ", min(repeatOf(e, "text:c"), 100)))
		}
	case "text:tab":
		if d.para > 0 {
			return false, d.add("\t")
		}
	case "text:line-break":
		d.br()
	case "office:annotation":
		d.aside(d.comments)
	case "text:note-body":
		d.aside(d.notes)
	case "presentation:notes":
		notes := d.o.text(UnitNotes, max(d.number, 1))
		notes.hidden = d.hidden
		// The slide's own piece comes before its notes.
		if d.at != nil {
			d.at.done()
		}
		d.aside(notes)
	case "draw:page":
		if d.kind == ODP {
			d.number++
			d.hidden = d.hiddenStyles["page/"+e.attr("draw:style-name")]
			d.at = d.o.text(UnitSlide, d.number)
			d.at.hidden = d.hidden
			d.comments = d.o.text(UnitComments, d.number)
			d.comments.hidden = d.hidden
		}
	case "table:table":
		if d.kind == ODS && d.cell == nil && d.row == nil && d.at == nil {
			d.number++
			d.hidden = d.hiddenStyles["table/"+e.attr("table:style-name")]
			d.at = d.o.text(UnitSheet, d.number)
			d.at.hidden, d.at.head = d.hidden, e.attr("table:name")
			d.comments = d.o.text(UnitComments, d.number)
			d.comments.hidden = d.hidden
			return false, nil
		}
		d.br()
	case "table:table-row":
		if d.kind == ODS && d.row == nil && d.at != nil && d.cell == nil {
			d.row = &odfRow{sheet: d.at, repeat: repeatOf(e, "table:number-rows-repeated")}
			d.row.text = (&out{left: d.o.left}).text(UnitSheet, d.number)
			return false, nil
		}
		d.cells = append(d.cells, 0)
	case "table:table-cell", "table:covered-table-cell":
		if d.row != nil && d.cell == nil {
			c := &odfCell{repeat: repeatOf(e, "table:number-columns-repeated"), formula: e.attr("table:formula") != ""}
			c.text = (&out{left: d.o.left}).text(UnitSheet, d.number)
			switch e.attr("office:value-type") {
			case "date":
				c.date = strings.Replace(e.attr("office:date-value"), "T", " ", 1)
			case "boolean":
				c.value = strings.ToUpper(e.attr("office:boolean-value"))
			case "string":
				c.value = e.attr("office:string-value")
			case "time":
				c.value = e.attr("office:time-value")
			default:
				c.value = e.attr("office:value")
			}
			d.cell, d.at = c, c.text
			return false, nil
		}
		if n := len(d.cells); n > 0 && d.at != nil {
			d.at.cell(d.cells[n-1] == 0)
			d.cells[n-1]++
		}
		d.inCell++
	}
	return false, nil
}

func (d *odfDoc) end(tag string) error {
	switch tag {
	case "text:p", "text:h":
		d.para = max(d.para-1, 0)
		d.br()
	case "office:annotation":
		d.goBack()
	case "text:note-body":
		d.goBack()
	case "presentation:notes":
		if d.at != nil {
			d.at.done()
		}
		d.goBack()
	case "draw:page":
		if d.kind == ODP && d.at != nil {
			d.at.done()
			d.comments.done()
			d.at = nil
		}
	case "table:table":
		if d.kind == ODS && d.row == nil && d.cell == nil && len(d.cells) == 0 && d.at != nil {
			d.at.done()
			d.comments.done()
			d.at = nil
			return nil
		}
		d.br()
	case "table:table-row":
		if d.row != nil && d.cell == nil && len(d.cells) == 0 {
			row := d.row
			d.row, d.at = nil, row.sheet
			return d.writeRow(row)
		}
		if n := len(d.cells); n > 0 {
			d.cells = d.cells[:n-1]
		}
		d.br()
	case "table:table-cell", "table:covered-table-cell":
		if d.cell != nil && d.inCell == 0 {
			c := d.cell
			d.cell, d.at = nil, d.row.sheet
			return d.writeCell(c)
		}
		d.inCell = max(d.inCell-1, 0)
	}
	return nil
}

// flushRow keeps what was read of the row at which the text ran full.
func (d *odfDoc) flushRow() {
	row := d.row
	row.text.o.left = math.MaxInt32
	if d.cell != nil {
		row.text.cell(row.cells == 0)
		_ = row.text.add(d.cell.text.b.String())
	}
	d.cell, d.row, d.at = nil, nil, row.sheet
	_ = d.writeRow(row)
}

// writeCell puts a cell of a sheet into its row, as often as the file repeats it.
func (d *odfDoc) writeCell(c *odfCell) error {
	d.o.cut = d.o.cut || c.text.o.cut
	v := c.text.b.String()
	switch {
	case c.date != "":
		v = c.date // the day as ISO 8601, whatever the language the file was written in
	case v == "":
		v = c.value
	}
	if v == "" {
		if c.formula {
			d.o.unread = true // a result that was never stored
		}
		return nil
	}
	if c.repeat > maxRepeat {
		d.o.cut = true
	}
	for range min(c.repeat, maxRepeat) {
		d.row.text.cell(d.row.cells == 0)
		d.row.cells++
		if err := d.row.text.add(v); err != nil {
			d.o.cut = true
			return d.writeRow(d.row)
		}
	}
	return nil
}

// writeRow puts a row into its sheet, as often as the file repeats it.
func (d *odfDoc) writeRow(row *odfRow) error {
	v := row.text.b.String()
	if v == "" {
		return nil
	}
	if row.repeat > maxRepeat {
		d.o.cut = true
	}
	for range min(row.repeat, maxRepeat) {
		row.sheet.line()
		if err := row.sheet.add(v); err != nil {
			return err
		}
	}
	return nil
}
