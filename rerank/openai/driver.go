// Package openai is the driver of the rerank port for a model server with the shape of llama.cpp and vLLM (POST /v1/rerank), at
// home (record 0078). The port (atoom.id/rerank) holds the limits, the places and the check of the order; atoom.id/model/openai
// holds the client. The driver holds the plain questions the server is checked with. The texts go to the server of the settings
// and nowhere else: no redirect is followed and no proxy is taken from the environment. No text and no message of the server is
// logged or put into an error.
package openai

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	client "atoom.id/model/openai"
	"atoom.id/rerank"
	rerankv1alpha1 "atoom.id/rerank/gen/atoom/rerank/v1alpha1"
)

// rules is the version of what the driver itself does to a text and to a score. A change that can change a score changes it, and
// with it the build.
const rules = "1"

// plain are the texts of the check. Each answers one of its questions and has nothing to do with the others.
var plain = []string{
	"A ripe banana has a yellow colour.",
	"On Monday the shop does open at eight in the morning.",
	"To boil an egg, put it in hot water for a few minutes.",
	"The cat does like to sleep on the warm windowsill.",
}

// checks are the questions the server is checked with. Only the order is looked at, so a weaker model passes and a wrong kind of
// model, or a badly wrong setting, does not. A server can give scores that mean nothing with no error: llama.cpp does with an
// embedding model started to re-rank. Such scores pass once in 256 times (4 to the power of 4), and a server that prefers a text or
// a place never does, since each text is the answer once, in its own place.
var checks = []rerank.Check{
	{Question: "What colour is a ripe banana?", Candidates: plain, Answer: 0},
	{Question: "When does the shop open on Monday?", Candidates: plain, Answer: 1},
	{Question: "How do I boil an egg?", Candidates: plain, Answer: 2},
	{Question: "Where does the cat like to sleep?", Candidates: plain, Answer: 3},
}

// Options are the settings of the driver.
type Options struct {
	// Client is the model server. Its Limits, Thinking, ServerShrinking, Temperature and TextOnly are not used.
	Client client.Options
	// ServerBatch is the candidates of one request to the server, 0 is [client.DefaultBatch].
	ServerBatch int
	// Limits are the limits in force; nil is [rerank.DefaultLimits]. The driver cannot count tokens: pair_tokens is 0.
	Limits *rerankv1alpha1.Limits
	// CheckEvery is how long a passed check is good; 0 is [rerank.DefaultCheckEvery].
	CheckEvery time.Duration
}

// New makes the driver. It opens no connection: the server is first reached by the first call.
func New(o Options) (*rerank.Service, error) {
	if o.ServerBatch == 0 {
		o.ServerBatch = client.DefaultBatch
	}
	r, err := client.NewReranker(o.Client, o.ServerBatch)
	if err != nil {
		return nil, err
	}
	info := r.Info()
	// The score of a pair can differ a little with what stands beside it in a request, so the batch is in the build.
	made, err := json.Marshal([]any{rules, info.Build, o.ServerBatch})
	if err != nil {
		return nil, fmt.Errorf("openai: the build: %w", err)
	}
	sum := sha256.Sum256(made)
	return rerank.New(rerank.Config{
		Backend: backend{r}, Engine: info.Engine, Build: "rerank-openai-" + rules + "-" + hex.EncodeToString(sum[:8]),
		Data: info.Data, Price: info.Price, Limits: o.Limits, Checks: checks, CheckEvery: o.CheckEvery, Logger: o.Client.Logger,
	})
}

// backend is the client as the port asks it.
type backend struct{ r *client.Reranker }

func (b backend) Rerank(ctx context.Context, question string, candidates []string) (rerank.Output, error) {
	got, err := b.r.Rerank(ctx, question, candidates)
	if err != nil {
		return rerank.Output{}, err
	}
	out := rerank.Output{Scores: make([]rerank.Score, len(got.Scores)), Usage: got.Usage}
	for i, s := range got.Scores {
		out.Scores[i] = rerank.Score{Value: s.Score, Refused: s.Refused}
	}
	return out, nil
}
