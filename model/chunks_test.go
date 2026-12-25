package model_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	"connectrpc.com/connect"

	"atoom.id/model"
)

// chunks is the rest of a request stream.
type chunks struct {
	list [][]byte
	read int
}

func (c *chunks) Receive() bool {
	if c.read >= len(c.list) {
		return false
	}
	c.read++
	return true
}

func (c *chunks) Chunk() ([]byte, bool) { return c.list[c.read-1], true }
func (c *chunks) Err() error            { return nil }

type stuck struct{}

func (stuck) Read([]byte) (int, error) { return 0, nil }

// A reader that fails, or a size that is not the announced one, is the host's own failure, and the host then cancels the call.
func TestSendChunksFromAReaderThatCannotBeTrusted(t *testing.T) {
	broken := errors.New("broken reader")
	for name, c := range map[string]struct {
		size uint64
		src  io.Reader
		want error
	}{
		"too few bytes":   {5, strings.NewReader("abc"), model.ErrSize},
		"too many bytes":  {2, strings.NewReader("abc"), model.ErrSize},
		"an error":        {5, iotest.ErrReader(broken), broken},
		"an error at end": {3, io.MultiReader(strings.NewReader("abc"), iotest.ErrReader(broken)), broken},
		"no progress":     {3, stuck{}, io.ErrNoProgress},
	} {
		err := model.SendChunks(t.Context(), []uint64{c.size}, []io.Reader{c.src}, func([]byte) error { return nil })
		var re *model.ReadError
		if !errors.As(err, &re) || !errors.Is(err, c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	var re *model.ReadError
	if err := model.SendChunks(t.Context(), []uint64{1}, nil, func([]byte) error { return nil }); !errors.As(err, &re) {
		t.Errorf("a picture with no reader: %v", err)
	}
	send := func([]byte) error { return io.EOF }
	if err := model.SendChunks(t.Context(), []uint64{3}, []io.Reader{strings.NewReader("abc")}, send); !errors.Is(err, model.ErrStopped) {
		t.Errorf("a driver that stopped: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := model.SendChunks(ctx, []uint64{3}, []io.Reader{strings.NewReader("abc")}, send)
	if connect.CodeOf(err) != connect.CodeCanceled {
		t.Errorf("a caller that is gone: %v", err)
	}
}

func testGate(t *testing.T) *model.Gate {
	t.Helper()
	gate, err := model.NewGate(model.GateConfig{Reach: model.ReachMachine, Pictures: true, Limits: model.Limits{
		TextBytes: 100, OutputTokens: 10, AnswerBytes: 100, WallMs: 1000, Concurrency: 4, Pictures: 2, PictureBytes: 3 << 20,
		PicturePixels: 100, SendPixelsSide: 10,
	}})
	if err != nil {
		t.Fatal(err)
	}
	return gate
}

// A large picture goes in several chunks, and the gate puts them together.
func TestAPictureInSeveralChunks(t *testing.T) {
	big := make([]byte, 2<<20+5)
	var sent [][]byte
	err := model.SendChunks(t.Context(), []uint64{uint64(len(big))}, []io.Reader{bytes.NewReader(big)}, func(b []byte) error {
		if len(b) > model.ChunkBytes {
			t.Errorf("a chunk of %d bytes", len(b))
		}
		sent = append(sent, slices.Clone(b))
		return nil
	})
	if err != nil || len(sent) != 3 {
		t.Fatalf("%d chunks, %v", len(sent), err)
	}
	asked := 0
	task := &model.Task{
		Version: "v", MaxOutputTokens: 1, AllowedReach: model.ReachMachine,
		Inputs: []model.Input{{Picture: &model.PictureInput{Size: uint64(len(big)), MediaType: "image/png"}}},
	}
	_, err = model.Do(t.Context(), testGate(t), task, &chunks{list: sent}, func(context.Context, *model.Question) (*model.Result, error) {
		asked++
		return &model.Result{}, nil
	})
	// Its bytes are no picture, which the gate says.
	if _, reason := model.Classify(err); reason != "kind" || asked != 0 {
		t.Errorf("a large picture: %v, asked %d times", err, asked)
	}
}

// An error of the call that is no refusal is engine, and nothing of it; no task is schema.
func TestWhatTheGatePassesOn(t *testing.T) {
	gate := testGate(t)
	task := &model.Task{Version: "v", MaxOutputTokens: 1, AllowedReach: model.ReachMachine, Inputs: []model.Input{{Text: "x"}}}
	for name, ask := range map[string]func(context.Context, *model.Question) (*model.Result, error){
		"an error": func(context.Context, *model.Question) (*model.Result, error) {
			return nil, errors.New("an error with a secret in it")
		},
		"nothing": func(context.Context, *model.Question) (*model.Result, error) { return nil, nil },
		"a wrapped refusal": func(context.Context, *model.Question) (*model.Result, error) {
			return nil, errors.Join(errors.New("secret"), model.Refuse(model.ReasonDenied, nil))
		},
	} {
		_, err := model.Do(t.Context(), gate, task, &chunks{}, ask)
		if _, reason := model.Classify(err); reason != "engine" || strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: %v", name, err)
		}
	}
	_, err := model.Do(t.Context(), gate, nil, &chunks{}, func(context.Context, *model.Question) (*model.Result, error) { return &model.Result{}, nil })
	if _, reason := model.Classify(err); reason != "schema" {
		t.Errorf("no task: %v", err)
	}
}
