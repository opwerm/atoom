package openai

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"time"

	"atoom.id/model"
)

// embedRules is the version of what the client itself does to a request for vectors and to its answer.
const embedRules = "1"

// MaxDimensions is the largest vector an [Embedder] may be made for.
const MaxDimensions = 1 << 14

// Embedder asks one server with the OpenAI shape for the vectors of texts (POST /v1/embeddings). It has the walls of [Client].
type Embedder struct {
	c          *Client
	tokens     *Client // the server's /tokenize
	dimensions int
	batch      int
}

// NewEmbedder makes it from the settings of a client. dimensions is the length of the model's vectors; batch is the texts of one
// request, 0 is [DefaultBatch]. Limits, Thinking, ServerShrinking and Temperature are not used. It opens no connection.
func NewEmbedder(o Options, dimensions, batch int) (*Embedder, error) {
	switch {
	case dimensions < 1 || dimensions > MaxDimensions:
		return nil, errors.New("openai: the dimensions are 1 to 16384")
	case batch < 0:
		return nil, errors.New("openai: the batch is not below 0")
	case batch == 0:
		batch = DefaultBatch
	}
	c, err := newTextClient(o, "/embeddings", "embed-"+embedRules, embedRules, dimensions)
	if err != nil {
		return nil, err
	}
	return &Embedder{c: c, tokens: tokenizer(c), dimensions: dimensions, batch: batch}, nil
}

// Info says which model is asked and where the texts go. It asks the server nothing.
func (e *Embedder) Info() Info { return e.c.info() }

// Embedding is what one text got: a vector of length 1, or the reason why it has none.
type Embedding struct {
	Vector []float32
	// Refused is "", or bound, broken, unfit or killed.
	Refused string
}

// Embedded is what [Embedder.Embed] gives.
type Embedded struct {
	// Items are one for each text, in the order of the texts; nil when the call failed.
	Items []Embedding
	// Usage is the sum over the requests, also of a call that failed.
	Usage    model.Usage
	Requests int // the requests that left for the server
	// Restarted says, of [PictureEmbedder.Embed], that the server was found started again while it was asked.
	Restarted bool
}

type embedRequest struct {
	Model          string   `json:"model"`
	Input          []string `json:"input"`
	EncodingFormat string   `json:"encoding_format"`
}

type embedEntry struct {
	Index     *int            `json:"index"`
	Embedding json.RawMessage `json:"embedding"`
}

// Embed asks for the vectors of the texts, as they are given: a prefix of a role is the driver's to add, and the driver holds the
// limits of a text and of a call. Nothing is cut. A text that the server cannot take is refused in its item and the others have
// vectors; an error, made with [model.Refuse], is a call that failed as a whole (engine, killed, quota, denied, slow). Before a
// text is refused killed, the server is asked for the vector of "a": if that fails, the call does. Vectors of another number of
// dimensions are denied: a wrong model or setting. ctx bounds the whole call.
func (e *Embedder) Embed(ctx context.Context, texts []string) (Embedded, error) {
	start := time.Now()
	out := Embedded{Items: make([]Embedding, len(texts))}
	var at []int
	for i, s := range texts {
		if sendable(s) {
			at = append(at, i)
		} else {
			out.Items[i].Refused = model.ReasonBroken
		}
	}
	k := &pieces[Embedding]{
		c: e.c,
		request: func(at []int) any {
			r := embedRequest{Model: e.c.o.Model, EncodingFormat: "float"}
			for _, i := range at {
				text := "a" // the probe: a letter
				if i != probe {
					text = texts[i]
				}
				r.Input = append(r.Input, text)
			}
			return r
		},
		// A number is at most 32 bytes with its comma and any space.
		limit:   func(at []int, _ int) int64 { return int64(len(at))*int64(32*e.dimensions+1024) + pieceRoom },
		read:    func(raw []byte, at []int) ([]Embedding, string) { return e.read(ctx, raw, len(at)) },
		refused: func(reason string) Embedding { return Embedding{Refused: reason} },
	}
	reason := k.ask(ctx, out.Items, at, e.batch)
	refused := 0
	for _, it := range out.Items {
		if it.Refused != "" {
			refused++
		}
	}
	err := k.end(ctx, "model: an embedding", reason, len(texts), refused, start)
	out.Usage, out.Requests = k.spent.usage(e.c.o.Price), k.spent.requests
	if err != nil {
		out.Items = nil
	}
	return out, err
}

// read reads an answer of n vectors. An entry with no vector at all makes it unreadable.
func (e *Embedder) read(ctx context.Context, raw []byte, n int) ([]Embedding, string) {
	res := struct {
		Data atMost[embedEntry] `json:"data"`
	}{Data: atMost[embedEntry]{most: n}}
	if json.Unmarshal(raw, &res) != nil {
		return nil, model.ReasonKilled
	}
	entries, ok := byIndex(res.Data.list, n, func(e embedEntry) *int { return e.Index })
	if !ok {
		return nil, model.ReasonKilled
	}
	out := make([]Embedding, n)
	for i, entry := range entries {
		if entry.Embedding == nil {
			return nil, model.ReasonKilled
		}
		v, values, reason := unit(entry.Embedding, e.dimensions)
		if reason == model.ReasonDenied {
			// A wrong model or setting: waiting repairs nothing, and no text is to blame.
			e.c.o.Logger.LogAttrs(ctx, slog.LevelError, "model: the vectors have another number of dimensions than the settings",
				slog.Int("dimensions", e.dimensions), slog.Int("values_at_least", values))
			return nil, reason
		}
		out[i] = Embedding{Vector: v, Refused: reason}
	}
	return out, ""
}

// unit reads a vector and makes its length 1. The reason is ""; denied for another number of values than dimensions, of which n
// then says how many, counted to one more than dimensions; or unfit for no values, one that is no finite number, or all zero.
func unit(raw json.RawMessage, dimensions int) (out []float32, n int, reason string) {
	// A null would be read as 0 into a number, so into a pointer.
	var values []*float64
	switch err := decodeAtMost(raw, &values, dimensions); {
	case errors.Is(err, errTooMany):
		return nil, dimensions + 1, model.ReasonDenied
	case err != nil || len(values) == 0:
		return nil, 0, model.ReasonUnfit
	case len(values) != dimensions:
		return nil, len(values), model.ReasonDenied
	}
	var largest float64
	for _, v := range values {
		if v == nil {
			return nil, 0, model.ReasonUnfit
		}
		largest = max(largest, math.Abs(*v))
	}
	if largest == 0 {
		return nil, 0, model.ReasonUnfit
	}
	// Divided by the largest first, so that no square overflows.
	var sum float64
	for _, v := range values {
		sum += (*v / largest) * (*v / largest)
	}
	norm := math.Sqrt(sum)
	out = make([]float32, dimensions)
	for i, v := range values {
		out[i] = float32(*v / largest / norm)
	}
	return out, dimensions, ""
}
