package openai

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"time"

	"atoom.id/model"
)

// rerankRules is the version of what the client itself does to a request for scores and to its answer.
const rerankRules = "1"

// Reranker asks one server with the shape of llama.cpp and vLLM how near candidates are to a question (POST /v1/rerank). It has
// the walls of [Client].
type Reranker struct {
	c     *Client
	batch int
}

// NewReranker makes it from the settings of a client. batch is the candidates of one request, 0 is [DefaultBatch]. Limits,
// Thinking, ServerShrinking and Temperature are not used. It opens no connection.
func NewReranker(o Options, batch int) (*Reranker, error) {
	switch {
	case batch < 0:
		return nil, errors.New("openai: the batch is not below 0")
	case batch == 0:
		batch = DefaultBatch
	}
	c, err := newTextClient(o, "/rerank", "rerank-"+rerankRules, rerankRules)
	if err != nil {
		return nil, err
	}
	return &Reranker{c: c, batch: batch}, nil
}

// Info says which model is asked and where the texts go. It asks the server nothing.
func (r *Reranker) Info() Info { return r.c.info() }

// Ranked is what one candidate got: a score, or the reason why it has none.
type Ranked struct {
	// Score is finite. Higher is nearer; only its order within one answer means anything.
	Score float32
	// Refused is "", or bound, broken, unfit or killed.
	Refused string
}

// Reranked is what [Reranker.Rerank] gives.
type Reranked struct {
	// Scores are one for each candidate, in the order of the candidates; nil when the call failed.
	Scores []Ranked
	// Usage is the sum over the requests, also of a call that failed.
	Usage    model.Usage
	Requests int // the requests that left for the server
}

type rerankRequest struct {
	Model     string   `json:"model"`
	Query     string   `json:"query"`
	Documents []string `json:"documents"`
}

type rerankEntry struct {
	Index *int     `json:"index"`
	Score *float64 `json:"relevance_score"`
}

// Rerank asks for a score of each candidate. Nothing is cut and nothing is sorted. A candidate that the server cannot take is
// refused in its item; an error, made with [model.Refuse], is a call that failed as a whole (engine, killed, quota, denied, slow,
// or bound for a question that is too long by itself). The port refuses an empty question before. ctx bounds the whole call.
func (r *Reranker) Rerank(ctx context.Context, question string, candidates []string) (Reranked, error) {
	start := time.Now()
	out := Reranked{Scores: make([]Ranked, len(candidates))}
	var at []int
	for i, s := range candidates {
		if sendable(s) {
			at = append(at, i)
		} else {
			out.Scores[i].Refused = model.ReasonBroken
		}
	}
	k := &pieces[Ranked]{
		c: r.c,
		request: func(at []int) any {
			q := rerankRequest{Model: r.c.o.Model, Query: question}
			for _, i := range at {
				text := "a" // the probe: a letter
				if i != probe {
					text = candidates[i]
				}
				q.Documents = append(q.Documents, text)
			}
			return q
		},
		// vLLM sends each document back; a JSON escape is six bytes.
		limit:   func(at []int, sent int) int64 { return 6*int64(sent) + int64(len(at))*1024 + pieceRoom },
		read:    func(raw []byte, at []int) ([]Ranked, bool) { return readScores(raw, len(at)) },
		refused: func(reason string) Ranked { return Ranked{Refused: reason} },
	}
	reason := k.ask(ctx, out.Scores, at, r.batch)
	// The server counts the question and a candidate together. When no candidate fits, one of a letter says whose fault it is.
	tooLong := func(i int) bool { return out.Scores[i].Refused == model.ReasonBound }
	if reason == "" && len(at) > 0 && !slices.ContainsFunc(at, func(i int) bool { return !tooLong(i) }) {
		if _, why := k.send(ctx, []int{probe}); why != "" {
			reason = k.why(ctx, why)
		}
	}
	refused := 0
	for _, s := range out.Scores {
		if s.Refused != "" {
			refused++
		}
	}
	err := k.end(ctx, "model: a re-ranking", reason, len(candidates), refused, start)
	out.Usage, out.Requests = k.spent.usage(r.c.o.Price), k.spent.requests
	if err != nil {
		out.Scores = nil
	}
	return out, err
}

func readScores(raw []byte, n int) ([]Ranked, bool) {
	res := struct {
		Results atMost[rerankEntry] `json:"results"`
	}{Results: atMost[rerankEntry]{most: n}}
	if json.Unmarshal(raw, &res) != nil {
		return nil, false
	}
	entries, ok := byIndex(res.Results.list, n, func(e rerankEntry) *int { return e.Index })
	if !ok {
		return nil, false
	}
	out := make([]Ranked, n)
	for i, e := range entries {
		// A number too large for the contract's float is not finite there.
		if e.Score == nil || math.IsInf(float64(float32(*e.Score)), 0) {
			out[i].Refused = model.ReasonUnfit
			continue
		}
		out[i].Score = float32(*e.Score)
	}
	return out, true
}
