package read

// presentation reads the slides in the order of the presentation, each with its notes and its comments. The layouts and the masters
// are not read: they hold what every slide of a design shows, and the words of their empty places.
func (p *pkg) presentation(main string, o *out) error {
	rels, err := p.relations(main)
	if err != nil {
		return err
	}
	var ids []string
	err = p.walk(main, handler{start: func(e element) (bool, error) {
		if e.tag == "p:sldId" {
			ids = append(ids, e.attr("r:id"))
			if len(ids) > p.limits.Entries {
				return false, ErrBound
			}
		}
		return false, nil
	}})
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for i, id := range ids {
		r, ok := rels.byID(id)
		if !ok || r.kind != "slide" {
			return ErrBroken
		}
		if seen[r.part] {
			continue
		}
		seen[r.part] = true
		if err := p.slide(r.part, i+1, o); err != nil {
			return err
		}
	}
	return nil
}

func (p *pkg) slide(part string, number int, o *out) error {
	rels, err := p.relations(part)
	if err != nil {
		return err
	}
	hidden, err := p.shapes(part, UnitSlide, number, false, o)
	if err != nil {
		return err
	}
	for _, notes := range rels.of("notesSlide") {
		if _, err := p.shapes(notes, UnitNotes, number, hidden, o); err != nil {
			return err
		}
	}
	comments := o.text(UnitComments, number)
	comments.hidden = hidden
	defer comments.done()
	for _, c := range rels.of("comments") {
		w := &words{o: o, t: comments, prefix: "a"}
		h := w.handler()
		start, end := h.start, h.end
		// The comments of the older form hold their text in an element of their own; the newer ones as a drawing does.
		h.start = func(e element) (bool, error) {
			if e.tag == "p:text" {
				w.taking = true
			}
			return start(e)
		}
		h.end = func(tag string) error {
			switch tag {
			case "p:text":
				w.taking = false
				w.br()
				return nil
			case "p:cm", "p188:cm", "p188:reply":
				w.br()
			}
			return end(tag)
		}
		if err := p.walk(c, h); err != nil {
			return err
		}
		comments.line()
	}
	return nil
}

// shapes reads the text of one slide or of its notes into a piece, and reports whether the slide is hidden.
func (p *pkg) shapes(part, unit string, number int, hidden bool, o *out) (bool, error) {
	t := o.text(unit, number)
	t.hidden = hidden
	defer t.done()
	w := &words{o: o, t: t, prefix: "a"}
	h := w.handler()
	start := h.start
	// The notes page has places of its own for the number of the slide, the date and the like, which are no notes.
	place := false
	h.start = func(e element) (bool, error) {
		switch e.tag {
		case "p:sld":
			if show := e.attr("show"); show == "0" || show == "false" {
				t.hidden = true
			}
		case "p:sp":
			place = false
		case "p:ph":
			if unit == UnitNotes {
				switch e.attr("type") {
				case "sldNum", "sldImg", "hdr", "ftr", "dt":
					place = true
				}
			}
		case "p:txBody":
			if place {
				return true, nil
			}
		}
		return start(e)
	}
	err := p.walk(part, h)
	return t.hidden, err
}
