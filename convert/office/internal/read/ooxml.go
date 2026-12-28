package read

import (
	"path"
	"strings"
)

// relation is one relationship of a part.
type relation struct {
	id string
	// kind is the last step of the relationship's type, such as "slide".
	kind string
	// part is the part it names, by its name in the zip.
	part string
}

type relations []relation

func (rs relations) byID(id string) (relation, bool) {
	for _, r := range rs {
		if r.id == id {
			return r, true
		}
	}
	return relation{}, false
}

// of are the parts of the relationships of a kind, each once, in their order.
func (rs relations) of(kind string) (parts []string) {
	seen := map[string]bool{}
	for _, r := range rs {
		if r.kind == kind && !seen[r.part] {
			seen[r.part] = true
			parts = append(parts, r.part)
		}
	}
	return parts
}

// maxRelations bounds the relationships of one part.
const maxRelations = 20_000

// relations reads the relationships of the part source, "" being the package. A relationship to outside the package is left alone:
// nothing outside the file is ever opened. A target that steps out of the package is broken.
func (p *pkg) relations(source string) (relations, error) {
	dir, base := path.Split(source)
	name := dir + "_rels/" + base + ".rels"
	if !p.has(name) {
		return nil, nil
	}
	var rs relations
	err := p.walk(name, handler{start: func(e element) (bool, error) {
		if e.tag != "Relationship" || e.attr("TargetMode") == "External" {
			return false, nil
		}
		target := e.attr("Target")
		if strings.HasPrefix(target, "/") {
			target = path.Clean(strings.TrimLeft(target, "/"))
		} else {
			target = path.Join(dir, target)
		}
		if target == ".." || strings.HasPrefix(target, "../") || strings.Contains(target, "\\") || len(rs) >= maxRelations {
			return false, ErrBroken
		}
		kind := e.attr("Type")
		rs = append(rs, relation{id: e.attr("Id"), kind: kind[strings.LastIndexByte(kind, '/')+1:], part: target})
		return false, nil
	}})
	return rs, err
}

// The content types of the main parts that are read.
const (
	mainPrefix   = "application/vnd.openxmlformats-officedocument."
	mainDocument = mainPrefix + "wordprocessingml.document.main+xml"
	mainTemplate = mainPrefix + "wordprocessingml.template.main+xml"
	mainBook     = mainPrefix + "spreadsheetml.sheet.main+xml"
	mainShow     = mainPrefix + "presentationml.presentation.main+xml"
)

// ooxml reads a package of Office Open XML, which its content types and its relationships name.
func (p *pkg) ooxml(o *out) error {
	if !p.has("[Content_Types].xml") || !p.has("_rels/.rels") {
		return ErrKind
	}
	root, err := p.relations("")
	if err != nil {
		return err
	}
	mains := root.of("officeDocument")
	if len(mains) != 1 {
		return ErrBroken
	}
	main := mains[0]
	var kind string
	err = p.walk("[Content_Types].xml", handler{start: func(e element) (bool, error) {
		if e.tag == "Override" && strings.EqualFold(strings.TrimPrefix(e.attr("PartName"), "/"), main) {
			kind = e.attr("ContentType")
		}
		return false, nil
	}})
	if err != nil {
		return err
	}
	switch kind {
	case mainDocument, mainTemplate:
		return p.document(main, o)
	case mainBook:
		return p.workbook(main, o)
	case mainShow:
		return p.presentation(main, o)
	}
	return ErrKind
}

// drawn marks what an element of a drawing says is there and is not read: a picture, a chart, a diagram or an embedded object.
func drawn(tag string, o *out) {
	switch tag {
	case "a:blip", "v:imagedata", "c:chart", "dgm:relIds", "o:OLEObject", "p:oleObj", "w:altChunk":
		o.unread = true
	}
}
