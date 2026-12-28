// Package plain is a driver of the rerank port for TESTS ONLY. It asks no model: a candidate scores the words of the question that
// it has, less a little for its length. Behind it stands a pretend server that does one piece of work at a time, in the order it
// came, as a small model server does. It exists to run every case of the conformance kit, to show how a driver uses the port, and
// to give a host's tests a driver with no dependency and no model.
package plain

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"atoom.id/model"
	"atoom.id/rerank"
	rerankv1alpha1 "atoom.id/rerank/gen/atoom/rerank/v1alpha1"
)

// The values of [Options.Check].
const (
	CheckRight = ""      // plain questions that the server orders right: checked
	CheckNone  = "none"  // no questions: unchecked
	CheckWrong = "wrong" // questions whose order the server does not give: the check fails
)

// Options are the settings of the test driver.
type Options struct {
	// Limits are the limits in force; nil is [DefaultLimits].
	Limits *rerankv1alpha1.Limits
	// Reach is the one the driver claims: it sends nothing anywhere. 0 is the machine.
	Reach rerankv1alpha1.Reach
	// Delay is what the server takes for one candidate.
	Delay time.Duration
	// Piece is the candidates of one request to the server; 0 is 4.
	Piece int
	// Check is one of CheckRight, CheckNone and CheckWrong.
	Check string
}

// DefaultLimits are the limits of the test driver.
func DefaultLimits() *rerankv1alpha1.Limits {
	return &rerankv1alpha1.Limits{
		Candidates: 32, QuestionBytes: 1 << 10, PairBytes: 4 << 10, PairTokens: 512, CallBytes: 64 << 10, WallMs: 30_000,
		Concurrency: 2,
	}
}

// Server is the pretend model server, the driver's backend. A token is a word.
type Server struct {
	queue sync.Mutex
	delay time.Duration
	piece int
}

func words(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

// Score is the score of a candidate for a question. It depends on the pair alone.
func Score(question, candidate string) float32 {
	has := words(candidate)
	var n float32
	for _, w := range words(question) {
		if slices.Contains(has, w) {
			n++
		}
	}
	return n - float32(len(candidate))/100000
}

// Rerank scores the candidates in pieces, one piece at a time.
func (s *Server) Rerank(ctx context.Context, question string, candidates []string) (rerank.Output, error) {
	var out rerank.Output
	var tokens, none uint64
	for piece := range slices.Chunk(candidates, s.piece) {
		s.queue.Lock()
		select {
		case <-ctx.Done():
		case <-time.After(time.Duration(len(piece)) * s.delay):
		}
		s.queue.Unlock()
		if err := ctx.Err(); err != nil {
			return rerank.Output{}, err
		}
		for _, c := range piece {
			tokens += uint64(len(strings.Fields(question)) + len(strings.Fields(c)))
			out.Scores = append(out.Scores, rerank.Score{Value: Score(question, c)})
		}
	}
	out.Usage = model.Usage{InputTokens: &tokens, OutputTokens: &none}
	return out, nil
}

// PairTokens counts the words.
func (s *Server) PairTokens(_ context.Context, question, candidate string) (uint64, error) {
	return uint64(len(strings.Fields(question)) + len(strings.Fields(candidate))), nil
}

// Config is the configuration of the test driver, for a test that changes one thing of it.
func Config(o Options) rerank.Config {
	if o.Limits == nil {
		o.Limits = DefaultLimits()
	}
	if o.Reach == rerankv1alpha1.Reach_REACH_UNSPECIFIED {
		o.Reach = rerankv1alpha1.Reach_REACH_MACHINE
	}
	if o.Piece == 0 {
		o.Piece = 4
	}
	c := rerank.Config{
		Backend: &Server{delay: o.Delay, piece: o.Piece},
		Engine:  model.Engine{Name: "plain", Version: "1", Model: "none", Service: "local"},
		Build:   "plain/1",
		Data:    model.DataFlow{Reach: model.Reach(o.Reach), Destination: "none"},
		Limits:  o.Limits,
	}
	if o.Check != CheckNone {
		for _, k := range []rerank.Check{
			{Question: "the first plain question", Candidates: []string{"the first plain question, answered", "something else"}},
			{Question: "the second plain question", Candidates: []string{"the second plain question, answered", "something else"}},
		} {
			if o.Check == CheckWrong {
				k.Answer = 1
			}
			c.Checks = append(c.Checks, k)
		}
	}
	return c
}

// New makes the test driver.
func New(o Options) (*rerank.Service, error) { return rerank.New(Config(o)) }
