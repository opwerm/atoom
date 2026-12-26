package openai

import (
	"embed"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"strings"

	port "atoom.id/embed"
	"atoom.id/strictjson"
)

// DefaultCard is the built-in card of a driver whose host names none.
const DefaultCard = "bge-m3"

// maxCardBytes bounds a card file: a reference vector of the largest model is under 90 KiB in it.
const maxCardBytes = 4 << 20

// cards are the built-in cards, one file for each. The entry of a model is never edited: a new revision is a new file.
//
//go:embed cards/*.json
var cards embed.FS

// card describes a model: what makes its space, and what the server is checked with.
type card struct {
	model      port.Model
	reference  []port.Reference
	similarity float64 // 0: the port's default
}

// cardFile is the form of a card (see the README).
type cardFile struct {
	Name           string   `json:"name"`
	Revision       string   `json:"revision"`
	Pooling        string   `json:"pooling"`
	Dimensions     uint32   `json:"dimensions"`
	Normalising    string   `json:"normalising"`
	QuestionPrefix string   `json:"question_prefix"`
	DocumentPrefix string   `json:"document_prefix"`
	Similarity     *float64 `json:"similarity"`
	Reference      []struct {
		Name string `json:"name"` // for people: it names the text
		Text string `json:"text"`
		// Vector is base64 of the values as float32, little endian.
		Vector string `json:"vector"`
	} `json:"reference"`
}

// loadCard gives the built-in card of name, or the card of the file.
func loadCard(name, file string) (card, error) {
	switch {
	case name != "" && file != "":
		return card{}, errors.New("openai: a built-in card or a card file, not both")
	case file != "":
		raw, err := readCard(file)
		if err != nil {
			return card{}, fmt.Errorf("openai: the card file: %w", err)
		}
		return parseCard(raw)
	}
	if name == "" {
		name = DefaultCard
	}
	raw, err := cards.ReadFile("cards/" + name + ".json")
	if err != nil {
		return card{}, fmt.Errorf("openai: the built-in cards are %s", strings.Join(Cards(), ", "))
	}
	return parseCard(raw)
}

// Cards are the names of the built-in cards.
func Cards() []string {
	entries, _ := cards.ReadDir("cards")
	var out []string
	for _, e := range entries {
		out = append(out, strings.TrimSuffix(e.Name(), ".json"))
	}
	slices.Sort(out)
	return out
}

func readCard(path string) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // the host's own setting
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, maxCardBytes+1))
	if err == nil && len(raw) > maxCardBytes {
		err = fmt.Errorf("over %d bytes", maxCardBytes)
	}
	return raw, err
}

// exactNames says that raw is one JSON object in which every member, also of a reference, has exactly the name of one of a card.
func exactNames(raw []byte) bool {
	o, ok := strictjson.ParseObject(raw)
	if !ok || !o.Only("name", "revision", "pooling", "dimensions", "normalising", "question_prefix", "document_prefix",
		"similarity", "reference") {
		return false
	}
	references, _ := o.Arr("reference")
	for _, r := range references {
		if r, ok := r.(*strictjson.Object); !ok || !r.Only("name", "text", "vector") {
			return false
		}
	}
	return true
}

func parseCard(raw []byte) (card, error) {
	bad := func(format string, args ...any) (card, error) {
		return card{}, fmt.Errorf("openai: the card: "+format, args...)
	}
	var f cardFile
	// encoding/json takes a member whose name differs in case only, so the names are checked first; the strict reader also refuses
	// a member twice.
	if !exactNames(raw) || json.Unmarshal(raw, &f) != nil {
		return bad("not one JSON object of the form of a card")
	}
	switch {
	case f.Name == "" || f.Revision == "" || f.Pooling == "":
		return bad("name, revision and pooling are required")
	case f.Dimensions == 0 || f.Dimensions > port.MaxDimensions:
		return bad("dimensions is 1 to %d", port.MaxDimensions)
	case f.Normalising != "l2":
		return bad(`normalising is "l2": the port gives vectors of length 1`)
	case f.Similarity != nil && !(*f.Similarity > 0 && *f.Similarity < 1):
		return bad("similarity is above 0 and below 1")
	}
	c := card{model: port.Model{
		Name: f.Name, Revision: f.Revision, Pooling: f.Pooling, Dimensions: f.Dimensions,
		QuestionPrefix: f.QuestionPrefix, DocumentPrefix: f.DocumentPrefix,
	}}
	if f.Similarity != nil {
		c.similarity = *f.Similarity
	}
	for i, r := range f.Reference {
		b, err := base64.StdEncoding.DecodeString(r.Vector)
		if err != nil || r.Text == "" || len(b) != 4*int(f.Dimensions) {
			return bad("reference %d has no text, or no vector of %d float32 values in base64", i, f.Dimensions)
		}
		v := make([]float32, f.Dimensions)
		for k := range v {
			v[k] = math.Float32frombits(binary.LittleEndian.Uint32(b[4*k:]))
		}
		c.reference = append(c.reference, port.Reference{Text: r.Text, Vector: v})
	}
	return c, nil
}
