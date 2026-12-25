package model

import (
	"bytes"
	"strings"
)

// Answer judges the final text of a model, for every driver. schema is nil for free text. cut says that the token limit ended it.
// answerBytes is Limits.answer_bytes. It returns the text of the answer, or the reason of the refusal: cut, unfit or bound.
//
// Free text is cleaned ([Clean]); a cut one is an answer. With a schema, a cut answer is never one. The answer must be one JSON
// value that fits the schema, after every string and name of it was cleaned, so that no escape hides a character; it is written
// again without space.
func Answer(schema *Schema, text string, cut bool, answerBytes uint64) (string, string) {
	if schema == nil {
		text = Clean(text)
		if strings.TrimSpace(text) == "" {
			if cut {
				return "", ReasonCut
			}
			return "", ReasonUnfit
		}
	} else {
		if cut {
			return "", ReasonCut
		}
		// No escape is longer than six bytes a byte, so a text above this is not worth parsing: it could fit answer_bytes only
		// through space, and a tree of its values takes many times its size. The division rounds up and does not overflow.
		if (uint64(len(text))+5)/6 > answerBytes {
			return "", ReasonBound
		}
		v, err := parseJSON(text)
		if err != nil {
			return "", ReasonUnfit
		}
		if v, err = cleanValue(v); err != nil || !schema.root.fits(v) {
			return "", ReasonUnfit
		}
		var b bytes.Buffer
		writeValue(&b, v)
		text = b.String()
	}
	if uint64(len(text)) > answerBytes {
		return "", ReasonBound
	}
	return text, ""
}
