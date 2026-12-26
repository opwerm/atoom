// Package plain is a driver of the embed port for TESTS ONLY. It asks no model: a vector is made of the SHA-256 of its text, so
// that nothing is near anything but itself. Behind it stands a pretend server that does one piece of work at a time, in the order it
// came, as a small model server does. It exists to run every case of the conformance kit, to show how a driver uses the port, and
// to give a host's tests a driver with no dependency and no model.
package plain

import (
	"context"
	"crypto/sha256"
	"slices"
	"strings"
	"sync"
	"time"

	"atoom.id/embed"
	embedv1alpha1 "atoom.id/embed/gen/atoom/embed/v1alpha1"
	"atoom.id/model"
)

// Dimensions is the length of the vectors.
const Dimensions = 16

// The values of [Options.Check].
const (
	CheckRight = ""      // reference vectors that the server gives: the space is checked
	CheckNone  = "none"  // no reference vectors: unchecked
	CheckWrong = "wrong" // vectors the server does not give: the check fails
)

// Options are the settings of the test driver.
type Options struct {
	// Limits are the limits in force; nil is [DefaultLimits].
	Limits *embedv1alpha1.Limits
	// Reach is the one the driver claims: it sends nothing anywhere. 0 is the machine.
	Reach embedv1alpha1.Reach
	// Delay is what the server takes for one text.
	Delay time.Duration
	// Piece is the texts of one request to the server; 0 is 4.
	Piece int
	// Check is one of CheckRight, CheckNone and CheckWrong.
	Check string
}

// DefaultLimits are the limits of the test driver.
func DefaultLimits() *embedv1alpha1.Limits {
	return &embedv1alpha1.Limits{
		Texts: 32, TextBytes: 4 << 10, TextTokens: 512, CallBytes: 64 << 10, WallMs: 30_000, Concurrency: 1, QuestionConcurrency: 2,
	}
}

// Server is the pretend model server, the driver's backend. A token is a word.
type Server struct {
	queue sync.Mutex
	delay time.Duration
	piece int
}

// Vector is the vector of a text, not yet of length 1.
func Vector(text string) []float32 {
	sum := sha256.Sum256([]byte(text))
	v := make([]float32, Dimensions)
	for i := range v {
		v[i] = float32(sum[i]) - 127.5
	}
	return v
}

// Embed sends the texts in pieces, one piece at a time.
func (s *Server) Embed(ctx context.Context, texts []string) (embed.Output, error) {
	var out embed.Output
	var words, none uint64
	for piece := range slices.Chunk(texts, s.piece) {
		s.queue.Lock()
		select {
		case <-ctx.Done():
		case <-time.After(time.Duration(len(piece)) * s.delay):
		}
		s.queue.Unlock()
		if err := ctx.Err(); err != nil {
			return embed.Output{}, err
		}
		for _, t := range piece {
			words += uint64(len(strings.Fields(t)))
			out.Items = append(out.Items, embed.Embedding{Vector: Vector(t)})
		}
	}
	out.Usage = model.Usage{InputTokens: &words, OutputTokens: &none}
	return out, nil
}

// Tokens counts the words.
func (s *Server) Tokens(_ context.Context, text string) (uint64, error) {
	return uint64(len(strings.Fields(text))), nil
}

// Config is the configuration of the test driver, for a test that changes one thing of it.
func Config(o Options) embed.Config {
	if o.Limits == nil {
		o.Limits = DefaultLimits()
	}
	if o.Reach == embedv1alpha1.Reach_REACH_UNSPECIFIED {
		o.Reach = embedv1alpha1.Reach_REACH_MACHINE
	}
	if o.Piece == 0 {
		o.Piece = 4
	}
	c := embed.Config{
		Backend: &Server{delay: o.Delay, piece: o.Piece},
		Model:   embed.Model{Name: "plain", Revision: "1", Pooling: "none", Dimensions: Dimensions},
		Engine:  model.Engine{Name: "plain", Version: "1", Model: "none", Service: "local"},
		Build:   "plain/1",
		Data:    model.DataFlow{Reach: model.Reach(o.Reach), Destination: "none"},
		Limits:  o.Limits,
	}
	if o.Check != CheckNone {
		for _, text := range []string{"the first reference text", "the second reference text"} {
			of := text
			if o.Check == CheckWrong {
				of = "another: " + text
			}
			c.Reference = append(c.Reference, embed.Reference{Text: text, Vector: Vector(of)})
		}
	}
	return c
}

// New makes the test driver.
func New(o Options) (*embed.Service, error) { return embed.New(Config(o)) }
