// Package openai is the driver of the embed port for a model server with the OpenAI shape, such as the llama.cpp server, at home
// (record 0078). The port (atoom.id/embed) holds the limits, the places and the check of the space; atoom.id/model/openai holds
// the client. The driver holds the card of the model: what makes its space, and the fixed texts the server is checked with. The
// texts go to the server of the settings and nowhere else: no redirect is followed and no proxy is taken from the environment.
// No text, no vector and no message of the server is logged or put into an error.
package openai

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"atoom.id/embed"
	embedv1alpha1 "atoom.id/embed/gen/atoom/embed/v1alpha1"
	client "atoom.id/model/openai"
)

// rules is the version of what the driver itself does to a text and to a vector. A change that can change a vector changes it,
// and with it the build. It is no part of the space.
const rules = "1"

// Options are the settings of the driver.
type Options struct {
	// Client is the model server. Its Limits, Thinking, ServerShrinking, Temperature and TextOnly are not used.
	Client client.Options
	// Card names a built-in card ([Cards]), "" is [DefaultCard]. CardFile is a file that replaces it. Both are not set.
	Card, CardFile string
	// ServerBatch is the texts of one request to the server, 0 is [client.DefaultBatch].
	ServerBatch int
	// Limits are the limits in force; nil is [embed.DefaultLimits]. With text_tokens 0 the tokens are not counted.
	Limits *embedv1alpha1.Limits
	// CheckEvery is how long a passed check of the space is good; 0 is [embed.DefaultCheckEvery].
	CheckEvery time.Duration
}

// New makes the driver. It opens no connection: the server is first reached by the first call.
func New(o Options) (*embed.Service, error) {
	c, err := loadCard(o.Card, o.CardFile)
	if err != nil {
		return nil, err
	}
	if o.ServerBatch == 0 {
		o.ServerBatch = client.DefaultBatch
	}
	e, err := client.NewEmbedder(o.Client, int(c.model.Dimensions), o.ServerBatch)
	if err != nil {
		return nil, err
	}
	limits := o.Limits
	if limits == nil {
		limits = embed.DefaultLimits()
	}
	var b embed.Backend = backend{e}
	if limits.GetTextTokens() > 0 {
		b = counting{backend{e}}
	}
	info := e.Info()
	// The vectors of a text can differ a little with what stands beside it in a request, so the batch is in the build.
	made, err := json.Marshal([]any{rules, info.Build, o.ServerBatch})
	if err != nil {
		return nil, fmt.Errorf("openai: the build: %w", err)
	}
	sum := sha256.Sum256(made)
	return embed.New(embed.Config{
		Backend: b, Model: c.model, Engine: info.Engine, Build: "embed-openai-" + rules + "-" + hex.EncodeToString(sum[:8]),
		Data: info.Data, Price: info.Price, Limits: limits, Reference: c.reference, Similarity: c.similarity,
		CheckEvery: o.CheckEvery, Logger: o.Client.Logger,
	})
}

// backend is the client as the port asks it.
type backend struct{ e *client.Embedder }

func (b backend) Embed(ctx context.Context, texts []string) (embed.Output, error) {
	got, err := b.e.Embed(ctx, texts)
	if err != nil {
		return embed.Output{}, err
	}
	out := embed.Output{Items: make([]embed.Embedding, len(got.Items)), Usage: got.Usage}
	for i, it := range got.Items {
		out.Items[i] = embed.Embedding{Vector: it.Vector, Refused: it.Refused}
	}
	return out, nil
}

// counting is a backend that also counts tokens: the port asks for one only where a limit of tokens is set.
type counting struct{ backend }

func (b counting) Tokens(ctx context.Context, text string) (uint64, error) {
	return b.e.Tokens(ctx, text)
}
