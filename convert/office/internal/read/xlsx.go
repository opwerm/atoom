package read

import (
	"strconv"
	"strings"
)

// sheet is one sheet as the workbook names it.
type sheet struct {
	name, id string
	hidden   bool
}

// book is what the cells of a workbook need from its other parts.
type book struct {
	p *pkg
	o *out
	// shared are the strings that cells name by their number.
	shared []string
	// styles are the kinds of dates of the cell styles, by the number of the style.
	styles   []dateKind
	date1904 bool
	// headers and footers of all sheets, each text once.
	headers, footers *distinct
}

// workbook reads the sheets in the order of the workbook, hidden ones too, each with its comments and the text boxes of its
// drawing. A formula gives the result that the file holds: nothing is computed.
func (p *pkg) workbook(main string, o *out) error {
	rels, err := p.relations(main)
	if err != nil {
		return err
	}
	b := &book{p: p, o: o, headers: o.distinct(UnitHeader), footers: o.distinct(UnitFooter)}
	var sheets []sheet
	err = p.walk(main, handler{start: func(e element) (bool, error) {
		switch e.tag {
		case "x:workbookPr":
			v := e.attr("date1904")
			b.date1904 = v == "1" || v == "true"
		case "x:sheet":
			sheets = append(sheets, sheet{name: e.attr("name"), id: e.attr("r:id"), hidden: e.attr("state") != "" && e.attr("state") != "visible"})
			if len(sheets) > p.limits.Entries {
				return false, ErrBound
			}
		}
		return false, nil
	}})
	if err != nil {
		return err
	}
	for _, part := range rels.of("sharedStrings") {
		if err := b.strings(part); err != nil {
			return err
		}
	}
	for _, part := range rels.of("styles") {
		if err := b.readStyles(part); err != nil {
			return err
		}
	}
	defer func() {
		b.headers.t.done()
		b.footers.t.done()
	}()
	seen := map[string]bool{}
	for i, s := range sheets {
		r, ok := rels.byID(s.id)
		if !ok {
			return ErrBroken
		}
		if r.kind != "worksheet" {
			o.unread = true // a chart sheet and the like
			continue
		}
		if seen[r.part] {
			continue
		}
		seen[r.part] = true
		if err := b.sheet(r.part, i+1, s); err != nil {
			return err
		}
	}
	return nil
}

// maxShared bounds the number of shared strings; their bytes are bounded as those of every part.
const maxShared = 4 << 20

// stringItem collects the text of one string of the spreadsheet's form: its runs, and not the reading hints of Japanese text.
type stringItem struct {
	b      strings.Builder
	taking bool
	// limit is the most bytes that are kept of one string: no cell can show more than the whole answer holds.
	limit uint64
}

func (s *stringItem) start(tag string) (skip bool) {
	switch tag {
	case "x:rPh":
		return true
	case "x:t":
		s.taking = true
	}
	return false
}

func (s *stringItem) end(tag string) {
	if tag == "x:t" {
		s.taking = false
	}
}

func (s *stringItem) chars(c []byte) {
	if s.taking && uint64(s.b.Len()) <= s.limit { //nolint:gosec // not negative
		s.b.Write(c)
	}
}

func (s *stringItem) take() string {
	v := s.b.String()
	s.b.Reset()
	return v
}

func (b *book) strings(part string) error {
	item := &stringItem{limit: b.p.limits.TextBytes}
	return b.p.walk(part, handler{
		start: func(e element) (bool, error) { return item.start(e.tag), nil },
		end: func(tag string) error {
			item.end(tag)
			if tag == "x:si" {
				if len(b.shared) >= maxShared {
					return ErrBound
				}
				b.shared = append(b.shared, item.take())
			}
			return nil
		},
		chars: func(c []byte) error { item.chars(c); return nil },
	})
}

// maxStyles bounds the cell styles and the number formats that are kept.
const maxStyles = 1 << 16

func (b *book) readStyles(part string) error {
	formats := map[string]dateKind{}
	inCellStyles := false
	return b.p.walk(part, handler{
		start: func(e element) (bool, error) {
			switch e.tag {
			case "x:numFmt":
				if len(formats) < maxStyles {
					formats[e.attr("numFmtId")] = formatKind(e.attr("formatCode"))
				}
			case "x:cellXfs":
				inCellStyles = true
			case "x:xf":
				if inCellStyles && len(b.styles) < maxStyles {
					id := e.attr("numFmtId")
					kind, own := formats[id]
					if !own {
						n, _ := strconv.Atoi(id)
						kind = builtInKind(n)
					}
					b.styles = append(b.styles, kind)
				}
			}
			return false, nil
		},
		end: func(tag string) error {
			if tag == "x:cellXfs" {
				inCellStyles = false
			}
			return nil
		},
	})
}

// cell is the cell that is open.
type cell struct {
	kind, style string
	value       strings.Builder
	formula     bool
	// stored says that the file holds a value for the cell, which for a formula is its result.
	stored bool
	taking bool
}

// show is what the cell shows.
func (b *book) show(c *cell, inline string) (string, error) {
	if c.kind == "inlineStr" {
		return inline, nil
	}
	if !c.stored {
		return "", nil
	}
	v := c.value.String()
	switch c.kind {
	case "s":
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil || n < 0 || n >= len(b.shared) {
			return "", ErrBroken
		}
		return b.shared[n], nil
	case "b":
		switch strings.TrimSpace(v) {
		case "1":
			return "TRUE", nil
		case "0":
			return "FALSE", nil
		}
	case "str", "e":
	case "d":
		return strings.Replace(v, "T", " ", 1), nil
	default:
		if n, err := strconv.Atoi(c.style); err == nil && n >= 0 && n < len(b.styles) && b.styles[n] != notDate {
			if date, ok := showDate(v, b.styles[n], b.date1904); ok {
				return date, nil
			}
		}
	}
	return v, nil
}

func (b *book) sheet(part string, number int, s sheet) error {
	rels, err := b.p.relations(part)
	if err != nil {
		return err
	}
	t := b.o.text(UnitSheet, number)
	t.hidden, t.head = s.hidden, s.name
	defer t.done()

	var (
		c      *cell
		cells  int // the cells of the row that show something
		inline = &stringItem{limit: b.p.limits.TextBytes}
		// headText collects a header or footer; footer says which.
		headText *strings.Builder
		footer   bool
	)
	err = b.p.walk(part, handler{
		start: func(e element) (bool, error) {
			drawn(e.tag, b.o)
			switch e.tag {
			case "x:row":
				cells = 0
			case "x:c":
				c = &cell{kind: e.attr("t"), style: e.attr("s")}
			case "x:v":
				if c != nil {
					c.stored, c.taking = true, true
				}
			case "x:f":
				if c != nil {
					c.formula = true
				}
				return true, nil
			case "x:oddHeader", "x:evenHeader", "x:firstHeader", "x:oddFooter", "x:evenFooter", "x:firstFooter":
				headText, footer = &strings.Builder{}, strings.HasSuffix(e.tag, "Footer")
			default:
				return inline.start(e.tag), nil
			}
			return false, nil
		},
		end: func(tag string) error {
			inline.end(tag)
			switch tag {
			case "x:v":
				if c != nil {
					c.taking = false
				}
			case "x:c":
				if c == nil {
					return nil
				}
				v, err := b.show(c, inline.take())
				if err != nil {
					return err
				}
				if c.formula && !c.stored {
					b.o.unread = true // a result that was never stored
				}
				c = nil
				if v == "" {
					return nil
				}
				t.cell(cells == 0)
				cells++
				return t.add(v)
			case "x:row":
				t.line()
			case "x:oddHeader", "x:evenHeader", "x:firstHeader", "x:oddFooter", "x:evenFooter", "x:firstFooter":
				if headText == nil {
					return nil
				}
				d := b.headers
				if footer {
					d = b.footers
				}
				v := headerText(headText.String())
				headText = nil
				return d.block(func(t *text) error { return t.add(v) })
			}
			return nil
		},
		chars: func(v []byte) error {
			inline.chars(v)
			switch {
			case c != nil && c.taking && uint64(c.value.Len()) <= b.p.limits.TextBytes: //nolint:gosec // not negative
				c.value.Write(v)
			case headText != nil && headText.Len() < maxHeader:
				headText.Write(v)
			}
			return nil
		},
	})
	if err != nil {
		return err
	}
	for _, drawing := range rels.of("drawing") {
		t.line()
		w := &words{o: b.o, t: t, prefix: "a"}
		if err := b.p.walk(drawing, w.handler()); err != nil {
			return err
		}
	}
	t.done()
	return b.comments(rels, number, s.hidden)
}

// comments reads the comments of a sheet. A file with threaded comments holds their text a second time as plain comments, for
// older programs: then the threaded ones alone are read.
func (b *book) comments(rels relations, number int, hidden bool) error {
	t := b.o.text(UnitComments, number)
	t.hidden = hidden
	defer t.done()
	parts, threaded := rels.of("threadedComment"), true
	if len(parts) == 0 {
		parts, threaded = rels.of("comments"), false
	}
	for _, part := range parts {
		item := &stringItem{limit: b.p.limits.TextBytes}
		err := b.p.walk(part, handler{
			start: func(e element) (bool, error) {
				if threaded && e.tag == "tc:text" {
					item.taking = true
				}
				return item.start(e.tag), nil
			},
			end: func(tag string) error {
				item.end(tag)
				if tag == "tc:text" {
					item.taking = false
				}
				if tag != "x:comment" && tag != "tc:text" {
					return nil
				}
				v := item.take()
				t.line()
				return t.add(v)
			},
			chars: func(c []byte) error { item.chars(c); return nil },
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// maxHeader bounds the text of one header or footer.
const maxHeader = 4 << 10

// headerText takes the codes out of a header or footer of a sheet: "&L" and its kin name the part of the page, "&P" and its kin
// stand for what is filled in at printing, and "&&" is one "&".
func headerText(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '&' {
			b.WriteByte(s[i])
			continue
		}
		if i++; i == len(s) {
			break
		}
		switch c := s[i]; {
		case c == '&':
			b.WriteByte('&')
		case c == 'L' || c == 'C' || c == 'R':
			b.WriteByte('\n')
		case c == '"': // the name of a font
			i = closingQuote(s, i)
		case c == 'K': // a colour: six characters
			i += 6
		case c >= '0' && c <= '9': // the size of the letters
			for i+1 < len(s) && s[i+1] >= '0' && s[i+1] <= '9' {
				i++
			}
		}
	}
	lines := strings.Split(b.String(), "\n")
	kept := lines[:0]
	for _, l := range lines {
		if l = strings.TrimSpace(l); l != "" {
			kept = append(kept, l)
		}
	}
	return strings.Join(kept, "\n")
}
