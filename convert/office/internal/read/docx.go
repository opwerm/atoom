package read

// words is the reading of the XML of a text document, and, with the prefix of its paragraphs, of the drawings of the others.
type words struct {
	o *out
	t *text
	// prefix is "w" for a text document and "a" for the text of a drawing: the paragraphs, tables and runs have the same names.
	prefix string
	// cells counts, for each row that is open, its cells; inCell the cells that are open.
	cells  []int
	inCell int
	// taking says that the text of the element that is open is text of the file.
	taking bool
}

// br ends a line, inside a cell it only keeps two words apart: a row is one line.
func (w *words) br() {
	if w.inCell > 0 {
		w.t.space()
	} else {
		w.t.line()
	}
}

func (w *words) handler() handler {
	return handler{
		start: func(e element) (bool, error) {
			drawn(e.tag, w.o)
			switch e.tag {
			// Properties hold no text, and their tab stops are no tabs. What a tracked change took out is not text of the file.
			case "w:pPr", "w:rPr", "a:pPr", "a:rPr", "a:endParaRPr", "w:del", "w:moveFrom":
				return true, nil
			case "w:footnote", "w:endnote":
				// The lines that stand above the notes are written as notes of a kind of their own.
				kind := e.attr("w:type")
				return kind == "separator" || kind == "continuationSeparator", nil
			case w.prefix + ":t", "m:t":
				w.taking = true
			case w.prefix + ":tab":
				return false, w.t.add("\t")
			case w.prefix + ":br", "w:cr":
				w.br()
			case "w:noBreakHyphen":
				return false, w.t.add("-")
			case w.prefix + ":tbl":
				w.br()
			case w.prefix + ":tr":
				w.cells = append(w.cells, 0)
			case w.prefix + ":tc":
				if n := len(w.cells); n > 0 {
					w.t.cell(w.cells[n-1] == 0)
					w.cells[n-1]++
				}
				w.inCell++
			case "w:txbxContent":
				w.br()
			}
			return false, nil
		},
		end: func(tag string) error {
			switch tag {
			case w.prefix + ":t", "m:t":
				w.taking = false
			case w.prefix + ":p", "w:txbxContent":
				w.br()
			case w.prefix + ":tc":
				w.inCell = max(w.inCell-1, 0)
			case w.prefix + ":tr":
				if n := len(w.cells); n > 0 {
					w.cells = w.cells[:n-1]
				}
				w.br()
			}
			return nil
		},
		chars: func(b []byte) error {
			if !w.taking {
				return nil
			}
			return w.t.add(string(b))
		},
	}
}

// readWords reads one part of a text document into t.
func (p *pkg) readWords(part string, o *out, t *text) error {
	w := &words{o: o, t: t, prefix: "w"}
	err := p.walk(part, w.handler())
	t.line()
	return err
}

// document reads a text document: its headers, its body, its footers, its footnotes and endnotes, and its comments.
func (p *pkg) document(main string, o *out) error {
	rels, err := p.relations(main)
	if err != nil {
		return err
	}
	// repeated reads the parts of a kind, each text of which is written once: a document holds a header for each of its sections.
	repeated := func(unit, kind string) error {
		d := o.distinct(unit)
		defer d.t.done()
		for _, part := range rels.of(kind) {
			err := d.block(func(t *text) error { return p.readWords(part, t.o, t) })
			if err != nil {
				return err
			}
		}
		return nil
	}
	whole := func(unit string, parts ...string) error {
		t := o.text(unit, 1)
		defer t.done()
		for _, part := range parts {
			if err := p.readWords(part, o, t); err != nil {
				return err
			}
		}
		return nil
	}
	if err := repeated(UnitHeader, "header"); err != nil {
		return err
	}
	if err := whole(UnitBody, main); err != nil {
		return err
	}
	if err := repeated(UnitFooter, "footer"); err != nil {
		return err
	}
	if err := whole(UnitNotes, append(rels.of("footnotes"), rels.of("endnotes")...)...); err != nil {
		return err
	}
	return whole(UnitComments, rels.of("comments")...)
}
