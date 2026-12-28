package read

import (
	"encoding/xml"
	"errors"
	"io"
)

// namespaces are the short names of the namespaces that are read, by their address. Both forms of OOXML, the transitional and the
// strict, have the same short names.
var namespaces = map[string]string{
	"http://schemas.openxmlformats.org/wordprocessingml/2006/main":            "w",
	"http://purl.oclc.org/ooxml/wordprocessingml/main":                        "w",
	"http://schemas.openxmlformats.org/drawingml/2006/main":                   "a",
	"http://purl.oclc.org/ooxml/drawingml/main":                               "a",
	"http://schemas.openxmlformats.org/presentationml/2006/main":              "p",
	"http://purl.oclc.org/ooxml/presentationml/main":                          "p",
	"http://schemas.openxmlformats.org/spreadsheetml/2006/main":               "x",
	"http://purl.oclc.org/ooxml/spreadsheetml/main":                           "x",
	"http://schemas.openxmlformats.org/officeDocument/2006/relationships":     "r",
	"http://purl.oclc.org/ooxml/officeDocument/relationships":                 "r",
	"http://schemas.openxmlformats.org/officeDocument/2006/math":              "m",
	"http://purl.oclc.org/ooxml/officeDocument/math":                          "m",
	"http://schemas.openxmlformats.org/markup-compatibility/2006":             "mc",
	"http://schemas.openxmlformats.org/drawingml/2006/chart":                  "c",
	"http://purl.oclc.org/ooxml/drawingml/chart":                              "c",
	"http://schemas.openxmlformats.org/drawingml/2006/diagram":                "dgm",
	"http://purl.oclc.org/ooxml/drawingml/diagram":                            "dgm",
	"urn:schemas-microsoft-com:vml":                                           "v",
	"urn:schemas-microsoft-com:office:office":                                 "o",
	"http://schemas.microsoft.com/office/spreadsheetml/2018/threadedcomments": "tc",
	"http://schemas.microsoft.com/office/powerpoint/2018/8/main":              "p188",
	"urn:oasis:names:tc:opendocument:xmlns:office:1.0":                        "office",
	"urn:oasis:names:tc:opendocument:xmlns:text:1.0":                          "text",
	"urn:oasis:names:tc:opendocument:xmlns:table:1.0":                         "table",
	"urn:oasis:names:tc:opendocument:xmlns:drawing:1.0":                       "draw",
	"urn:oasis:names:tc:opendocument:xmlns:style:1.0":                         "style",
	"urn:oasis:names:tc:opendocument:xmlns:presentation:1.0":                  "presentation",
	"urn:oasis:names:tc:opendocument:xmlns:svg-compatible:1.0":                "svg",
	"urn:oasis:names:tc:opendocument:xmlns:manifest:1.0":                      "manifest",
	"http://schemas.openxmlformats.org/package/2006/relationships":            "",
	"http://schemas.openxmlformats.org/package/2006/content-types":            "",
}

// tag is the short form of a name, such as "w:p". A name of a namespace that is not read keeps a mark, so that it is taken for no
// element of another.
func tag(n xml.Name) string {
	if n.Space == "" {
		return n.Local
	}
	short, known := namespaces[n.Space]
	switch {
	case !known:
		return "?:" + n.Local
	case short == "":
		return n.Local
	}
	return short + ":" + n.Local
}

// element is the start of an element.
type element struct {
	tag   string
	attrs []xml.Attr
}

// attr is the value of an attribute by its short name, such as "r:id", or "" when it is not there. An attribute without a prefix has
// none in its short name.
func (e element) attr(name string) string {
	for _, a := range e.attrs {
		if tag(a.Name) == name {
			return a.Value
		}
	}
	return ""
}

// handler is what reads a part. Every member may be nil.
type handler struct {
	// start says of an element whether it and all inside it are left out: then there is no end for it.
	start func(element) (skip bool, err error)
	end   func(tag string) error
	chars func([]byte) error
}

// walk reads the XML of a part. It reads no document type, no entity but those of XML itself, no character set but UTF-8 and nothing
// outside the part. Of an alternate content it reads the first choice and not the fallback, which says the same once more.
func (p *pkg) walk(name string, h handler) error {
	r, err := p.part(name)
	if err != nil {
		return err
	}
	defer r.Close()
	d := xml.NewDecoder(r)
	var (
		depth   int
		skipped int    // the depth of the element that is left out; 0 is none
		chosen  []bool // for each alternate content that is open, whether a choice was read
	)
	for {
		r.token = 0
		t, err := d.Token()
		if err != nil {
			switch {
			case r.err != nil && !errors.Is(r.err, io.EOF):
				return r.err
			case errors.Is(err, io.EOF) && depth == 0:
				return nil
			}
			return ErrBroken
		}
		switch t := t.(type) {
		case xml.Directive:
			return ErrBroken // a document type, with which a file defines entities of its own
		case xml.StartElement:
			depth++
			p.elements++
			p.attributes += len(t.Attr)
			if depth > p.limits.Depth || p.elements > p.limits.Elements || p.attributes > p.limits.Attributes {
				return ErrBound
			}
			if skipped != 0 {
				continue
			}
			e := element{tag(t.Name), t.Attr}
			switch e.tag {
			case "mc:AlternateContent":
				chosen = append(chosen, false)
				continue
			case "mc:Choice":
				if n := len(chosen); n > 0 {
					if chosen[n-1] {
						skipped = depth
					}
					chosen[n-1] = true
				}
				continue
			case "mc:Fallback":
				if n := len(chosen); n > 0 && chosen[n-1] {
					skipped = depth
				}
				continue
			}
			if h.start == nil {
				continue
			}
			skip, err := h.start(e)
			if err != nil {
				return err
			}
			if skip {
				skipped = depth
			}
		case xml.EndElement:
			depth--
			if skipped != 0 {
				if depth < skipped {
					skipped = 0
				}
				continue
			}
			switch name := tag(t.Name); name {
			case "mc:AlternateContent":
				if len(chosen) > 0 {
					chosen = chosen[:len(chosen)-1]
				}
			case "mc:Choice", "mc:Fallback":
			default:
				if h.end == nil {
					continue
				}
				if err := h.end(name); err != nil {
					return err
				}
			}
		case xml.CharData:
			if skipped == 0 && h.chars != nil && depth > 0 {
				if err := h.chars(t); err != nil {
					return err
				}
			}
		}
	}
}
