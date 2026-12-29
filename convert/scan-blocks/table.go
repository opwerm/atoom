package scanblocks

import (
	"regexp"
	"strings"
)

// A model answers for a table in OTSL: a tag starts each cell and <nl> ends a row. <fcel> is a cell with text, <ecel> an empty one,
// and <lcel>, <ucel> and <xcel> are the further places of a joined cell.
var otslTag = regexp.MustCompile(`<(?:fcel|ecel|lcel|ucel|xcel|nl)>`)

const otslRowEnd = "<nl>"

// tableText makes rows of an answer in OTSL, one a line with a tab between cells. A joined cell's text comes once, and its further
// places stay empty, so that the columns stay under each other. Text with no cell tag is no OTSL and comes back as it is.
func tableText(s string) string {
	if !strings.Contains(s, "<fcel>") && !strings.Contains(s, "<ecel>") {
		return strings.TrimSpace(s)
	}
	var rows, cells []string
	end := func() {
		if row := strings.TrimRight(strings.Join(cells, "\t"), "\t"); row != "" {
			rows = append(rows, row)
		}
		cells = cells[:0]
	}
	tag, from := "", 0
	// part takes what stands after a tag, up to the next one.
	part := func(to int) {
		text := strings.Join(strings.FieldsFunc(s[from:to], func(r rune) bool { return r == '\t' || r == '\n' || r == '\r' }), " ")
		text = strings.TrimSpace(text)
		// Outside a cell only a text that is there is kept.
		if text != "" || tag != "" && tag != otslRowEnd {
			cells = append(cells, text)
		}
	}
	for _, m := range otslTag.FindAllStringIndex(s, -1) {
		part(m[0])
		tag, from = s[m[0]:m[1]], m[1]
		if tag == otslRowEnd {
			end()
		}
	}
	part(len(s))
	end()
	return strings.Join(rows, "\n")
}
