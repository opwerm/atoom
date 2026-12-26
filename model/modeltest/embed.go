package modeltest

// The stand-in for /v1/embeddings and /v1/rerank, after the llama.cpp server. A mark in one text, or in one candidate, acts on
// the request that holds it; the behaviours below spoil only the entry of the marked text.

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"slices"
	"strings"
)

// The behaviours of the endpoints of texts. The statuses, [Dies], [BrokenOff], [Stall], [Garbage], [Redirect] and [Oversized]
// hold for them too.
const (
	TooLongBatch    Behaviour = "400-batch"      // the input does not fit the physical batch, as llama.cpp says it
	ShortVector     Behaviour = "short-vector"   // one dimension less
	WideVector      Behaviour = "wide-vector"    // one dimension more
	NullNumber      Behaviour = "null-number"    // a value or a score that is null, as a server writes a NaN
	HugeNumber      Behaviour = "huge-number"    // a value or a score of 1e300
	ImmenseNumber   Behaviour = "immense-number" // a value or a score of 1e999, which fits no number
	ZeroVector      Behaviour = "zero-vector"    // all values 0
	LongVector      Behaviour = "long-vector"    // a good vector that is not of length 1
	NoIndex         Behaviour = "no-index"       // the entry names no index
	OutOfRange      Behaviour = "index-range"    // the entry names an index that no input has
	SameIndex       Behaviour = "same-index"     // the entry names index 0, whichever it is
	ExtraEntry      Behaviour = "extra-entry"    // the entry comes twice
	MissingEntry    Behaviour = "missing-entry"  // the entry does not come
	NegativeRanking Behaviour = "negative"       // a score below zero, which is a good one
	NoValue         Behaviour = "no-value"       // the entry has no vector or score field
	NullVector      Behaviour = "null-vector"    // the vector is null
	EmptyVector     Behaviour = "empty-vector"   // the vector is an empty array
	NoTokenizer     Behaviour = "501"            // /tokenize is not supported
)

// Dimensions is the length of the stand-in's vectors.
const Dimensions = 1024

// Vector is the stand-in's vector of a text, of length 1: the same text, the same vector.
func Vector(text string) []float32 {
	out := make([]float32, 0, Dimensions)
	var sum float64
	seed := sha256.Sum256([]byte(text))
	for block := uint32(0); len(out) < Dimensions; block++ {
		h := sha256.Sum256(binary.BigEndian.AppendUint32(seed[:], block))
		for i := 0; i < len(h) && len(out) < Dimensions; i += 2 {
			v := float32(int16(binary.BigEndian.Uint16(h[i:]))) / 32768 //nolint:gosec // any 16 bits are a value
			out = append(out, v)
			sum += float64(v) * float64(v)
		}
	}
	for i := range out {
		out[i] = float32(float64(out[i]) / math.Sqrt(sum))
	}
	return out
}

// Score is the stand-in's score of a candidate for a question: the words of the question that the candidate has, less a little for
// its length. It depends on the pair alone.
func Score(question, candidate string) float32 {
	words := strings.Fields(strings.ToLower(candidate))
	var n float32
	for _, w := range strings.Fields(strings.ToLower(question)) {
		if slices.Contains(words, w) {
			n++
		}
	}
	return n - float32(len(candidate))/100000
}

// Tokens is the stand-in's count of the tokens of a text: its words and two marks.
func Tokens(text string) int { return len(strings.Fields(text)) + 2 }

// tokenize is the shape of the llama.cpp server's /tokenize.
type tokenize struct{}

func (tokenize) decode(_ *http.Request, body []byte) (*Seen, error) {
	var req struct {
		Content    string `json:"content"`
		AddSpecial bool   `json:"add_special"`
	}
	if err := json.Unmarshal(body, &req); err != nil || req.Content == "" || !req.AddSpecial {
		return nil, errors.New("openai: not a request to count the tokens of a text with its marks")
	}
	return &Seen{Shape: "tokenize", Parts: []Part{{Text: req.Content}}}, nil
}

func (tokenize) write(w http.ResponseWriter, r reply) {
	switch {
	case r.behaviour == Loading:
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": map[string]any{
			"message": "Loading model", "type": "unavailable_error", "code": http.StatusServiceUnavailable,
		}})
	case r.behaviour == NoTokenizer:
		writeJSON(w, http.StatusNotImplemented, map[string]any{"error": map[string]any{
			"message": "not supported: " + r.echo, "type": "not_supported_error", "code": http.StatusNotImplemented,
		}})
	case writeStatus(w, r):
	case r.behaviour == NoValue:
		writeJSON(w, http.StatusOK, map[string]any{})
	default:
		ids := make([]int, Tokens(r.parts[0].Text))
		for i := range ids {
			ids[i] = 1000 + i
		}
		writeJSON(w, http.StatusOK, map[string]any{"tokens": ids})
	}
}

// texts is the shape of an endpoint that takes texts.
type texts struct {
	s      *Server
	rerank bool
}

func (t texts) decode(r *http.Request, body []byte) (*Seen, error) {
	var req struct {
		Model          string   `json:"model"`
		Input          []string `json:"input"`
		EncodingFormat string   `json:"encoding_format"`
		Query          string   `json:"query"`
		Documents      []string `json:"documents"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, errors.New("openai: not a request")
	}
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		return nil, errors.New("openai: no JSON content type")
	}
	seen := &Seen{Shape: "embeddings", Model: req.Model}
	list := req.Input
	if t.rerank {
		seen.Shape, seen.Question, list = "rerank", req.Query, req.Documents
		if req.Query == "" {
			return nil, errors.New("openai: no query")
		}
	} else if req.EncodingFormat != "float" {
		return nil, errors.New("openai: an encoding that is not float")
	}
	if len(list) == 0 || slices.Contains(list, "") {
		return nil, errors.New("openai: no input, or an empty one")
	}
	for _, s := range list {
		seen.Parts = append(seen.Parts, Part{Text: s})
	}
	return seen, nil
}

func (t texts) write(w http.ResponseWriter, r reply) {
	over := func(p Part) bool { return t.s.BatchBytes > 0 && len(r.question)+len(p.Text) > t.s.BatchBytes }
	switch {
	case r.behaviour == TooLongBatch || slices.ContainsFunc(r.parts, over):
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{
			"code": http.StatusBadRequest, "type": "invalid_request_error",
			"message": "input (1700 tokens) is too large to process. increase the physical batch size (current batch size: 1536)",
		}})
		return
	case r.behaviour == Loading:
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": map[string]any{
			"message": "Loading model", "type": "unavailable_error", "code": http.StatusServiceUnavailable,
		}})
		return
	case writeStatus(w, r):
		return
	}
	var entries []map[string]any
	for i, p := range r.parts {
		b := OK
		if m := markPattern.FindStringSubmatch(p.Text); m != nil {
			b = Behaviour(m[1])
		}
		e := map[string]any{"index": i}
		if t.rerank {
			e["relevance_score"] = scoreValue(b, r.question, p.Text)
			e["document"] = map[string]any{"text": p.Text} // as vLLM sends it back
		} else {
			e["object"], e["embedding"] = "embedding", vectorValue(b, p.Text)
		}
		switch b {
		case MissingEntry:
			continue
		case NoValue:
			delete(e, "embedding")
			delete(e, "relevance_score")
		case NoIndex:
			delete(e, "index")
		case OutOfRange:
			e["index"] = len(r.parts)
		case SameIndex:
			e["index"] = 0
		case ExtraEntry:
			entries = append(entries, e)
		}
		entries = append(entries, e)
	}
	// Out of order on purpose: only the index says which input an entry is of.
	slices.Reverse(entries)
	out := map[string]any{"object": "list"}
	if t.rerank {
		out["results"] = entries
	} else {
		out["data"] = entries
	}
	if r.behaviour != NoUsage {
		out["usage"] = map[string]any{"prompt_tokens": InputTokens, "total_tokens": InputTokens}
	}
	writeJSON(w, http.StatusOK, out)
}

func scoreValue(b Behaviour, question, candidate string) any {
	switch b {
	case NullNumber:
		return nil
	case HugeNumber:
		return 1e300
	case ImmenseNumber:
		return json.RawMessage("1e999")
	case NegativeRanking:
		return -11.5
	}
	return Score(question, candidate)
}

func vectorValue(b Behaviour, text string) any {
	v := Vector(text)
	out := make([]any, len(v))
	for i, f := range v {
		if b == LongVector {
			f *= 3
		}
		out[i] = f
	}
	switch b {
	case NullVector:
		return nil
	case EmptyVector:
		return []any{}
	case ShortVector:
		return out[1:]
	case WideVector:
		return append(out, 0.5)
	case ZeroVector:
		for i := range out {
			out[i] = 0
		}
	case NullNumber:
		out[7] = nil
	case HugeNumber:
		// Beyond a float of the contract, and alone beside values near 1: it must not overflow the norm.
		out[7] = 1e300
	case ImmenseNumber:
		out[7] = json.RawMessage("1e999")
	}
	return out
}
