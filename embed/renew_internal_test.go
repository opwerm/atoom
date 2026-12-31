package embed

import (
	"context"
	"testing"

	"atoom.id/model"
)

type counted struct{ n int }

func (c *counted) Embed(context.Context, []string) (Output, error) {
	c.n++
	return Output{Items: []Embedding{{Vector: []float32{1, 0}}}}, nil
}

// A renewal does not repeat a check that a call has just made: with a pass that is not due it sends nothing.
func TestARenewalDoesNotRepeatACheck(t *testing.T) {
	b := &counted{}
	s, err := New(Config{
		Backend: b, Model: Model{Name: "m", Dimensions: 2}, Engine: model.Engine{Name: "e", Version: "1", Model: "m", Service: "local"},
		Build: "b", Data: model.DataFlow{Reach: model.ReachMachine},
		Reference: []Reference{{Text: "reference", Vector: []float32{1, 0}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	s.texts.state.pass(s.texts.state.start())
	if _, _, ran := s.renew(t.Context()); ran || b.n != 0 {
		t.Errorf("run %v, %d requests", ran, b.n)
	}
}

// A renewal does not begin while a call wants the turn, and a call that comes gives up the renewal at work.
func TestARenewalMakesWayForACall(t *testing.T) {
	var y yield
	given, stop := context.WithCancel(t.Context())
	defer stop()
	done := y.call()
	if y.begin(stop) {
		t.Error("began while a call wants the turn")
	}
	done()
	if !y.begin(stop) || given.Err() != nil {
		t.Fatal("did not begin with no call")
	}
	defer y.call()()
	if given.Err() == nil {
		t.Error("the renewal at work was not given up")
	}
}
