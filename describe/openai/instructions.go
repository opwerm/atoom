package openai

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
)

// The ways of asking, the values of [Options.Ask].
const (
	// AskText asks one question for a description in free text. text_seen stays empty, and the visible words are in the
	// description.
	AskText = "text"
	// AskTextAndScan asks a second question for text_seen: two requests for each picture.
	AskTextAndScan = "text-and-scan"
	// AskFields asks one question for description and text_seen, as JSON.
	AskFields = "fields"
)

// builtInVersion names the built-in instructions below. A change of one word of them, or of the hints line, changes it.
const builtInVersion = "describe-1"

// The built-in instructions. The text of the description and the text of a scan are those a first consumer measured or uses;
// none of them was measured with a model of this driver's, so no answer is from a tested text ([Capabilities]).
const (
	describeText = "Describe this photo in 2-3 plain English sentences for search: what is shown, where it seems to be, " +
		"visible text word for word. Do not guess names of people."
	describeFields = "Describe this photo for search. In \"description\" give 2-3 plain English sentences: what is shown and " +
		"where it seems to be. In \"text_seen\" give the visible text word for word, or an empty string. Do not guess names of people."
	hintsText = "After the picture come facts from the host. Use a fact only for what the picture shows, and say nothing that " +
		"the picture does not show."
	scanText = "Write down all text on this page exactly, keep the reading order and the language, no comments. " +
		"If there is no text, answer with the single word NONE."
)

const fieldsSchema = `{"type":"object","properties":{"description":{"type":"string"},"text_seen":{"type":"string"}},` +
	`"required":["description","text_seen"],"additionalProperties":false}`

// noText is the answer of the scan question for a picture with no text.
const noText = "NONE"

const maxInstructionsBytes = 16 << 10

// maxSystemBytes bounds the system message: a text that names the language many times grows with it.
const maxSystemBytes = 64 << 10

// languagePlace in an instructions text is replaced by the language of the answer.
const languagePlace = "{language}"

var languageTag = regexp.MustCompile(`^[A-Za-z]{2,8}(-[A-Za-z0-9]{1,8})*$`)

// instructions are the words to the model.
type instructions struct {
	version   string
	languages []string
	describe  string
	hints     string
	textSeen  string
}

func builtIn(ask string) instructions {
	i := instructions{version: builtInVersion + "-" + ask, languages: []string{"en"}, describe: describeText, hints: hintsText, textSeen: scanText}
	if ask == AskFields {
		i.describe = describeFields
	}
	return i
}

// fileInstructions reads the installer's own words, a JSON document:
//
//	{"languages": ["en", "nl"], "describe": "... {language} ...", "hints": "...", "text_seen": "..."}
//
// languages and describe are required; hints and text_seen default to the built-in ones. With more than one language, describe
// holds {language}, which becomes the tag of the answer's language. The form of the answer and the checks are not in it.
func fileInstructions(path, ask string) (instructions, error) {
	bad := func(format string, args ...any) (instructions, error) {
		return instructions{}, fmt.Errorf("openai: the instructions file: "+format, args...)
	}
	f, err := os.Open(path) //nolint:gosec // the host's own setting
	if err != nil {
		return bad("%w", err)
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, maxInstructionsBytes+1))
	if err != nil {
		return bad("%w", err)
	}
	if len(raw) > maxInstructionsBytes {
		return bad("over %d bytes", maxInstructionsBytes)
	}
	var doc struct {
		Languages []string `json:"languages"`
		Describe  string   `json:"describe"`
		Hints     string   `json:"hints"`
		TextSeen  string   `json:"text_seen"`
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&doc); err != nil || d.Decode(&struct{}{}) != io.EOF {
		return bad("not one JSON object of languages, describe, hints and text_seen")
	}
	sum := sha256.Sum256(raw)
	i := builtIn(ask)
	i.version, i.languages, i.describe = "file-sha256:"+hex.EncodeToString(sum[:]), doc.Languages, doc.Describe
	if doc.Hints != "" {
		i.hints = doc.Hints
	}
	if doc.TextSeen != "" {
		i.textSeen = doc.TextSeen
	}
	switch {
	case len(doc.Languages) == 0:
		return bad("no languages")
	case strings.TrimSpace(doc.Describe) == "":
		return bad("no describe text")
	case len(doc.Languages) > 1 && !strings.Contains(doc.Describe, languagePlace):
		return bad("with more than one language, describe holds %s", languagePlace)
	}
	for _, l := range doc.Languages {
		if !languageTag.MatchString(l) {
			return bad("a language is a BCP 47 tag")
		}
	}
	return i, nil
}

// system is the system message of a question for a description in the language.
func (i instructions) system(language string, hints bool) string {
	s := i.describe
	if hints {
		s += "\n" + i.hints
	}
	return strings.ReplaceAll(s, languagePlace, language)
}

// longest is the length of the longest system message of these instructions.
func (i instructions) longest() int {
	n := 0
	for _, l := range i.languages {
		n = max(n, len(i.system(l, true)))
	}
	return n
}

var errNoPictures = errors.New("openai: a model that takes no pictures cannot describe one")
