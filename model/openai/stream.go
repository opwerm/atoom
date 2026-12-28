package openai

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"

	"atoom.id/model"
)

// An answer in pieces: server-sent events, each a line "data: " with one JSON value, and "[DONE]" as the last.

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type delta struct {
	Index        int    `json:"index"`
	FinishReason string `json:"finish_reason"`
	Delta        struct {
		Content *string `json:"content"`
		Refusal *string `json:"refusal"`
	} `json:"delta"`
}

type deltas []delta

// UnmarshalJSON decodes at most maxChoices.
func (p *deltas) UnmarshalJSON(raw []byte) error {
	return decodeAtMost(raw, (*[]delta)(p), maxChoices)
}

var errLongLine = errors.New("openai: a line of the answer is too long")

// events reads the values of a stream.
type events struct {
	r     *bufio.Reader
	limit int
}

// line is the next line without its end. It is valid until the next one.
func (e *events) line() ([]byte, error) {
	var long []byte
	for {
		part, err := e.r.ReadSlice('\n')
		if len(long)+len(part) > e.limit {
			return nil, errLongLine
		}
		switch {
		case errors.Is(err, bufio.ErrBufferFull):
			long = append(long, part...)
			continue
		case err != nil && (!errors.Is(err, io.EOF) || len(long)+len(part) == 0):
			return nil, err
		case long != nil:
			part = append(long, part...)
		}
		return bytes.TrimRight(part, "\r\n"), nil
	}
}

// next is the value of the next event; comments, other fields and empty lines are passed over.
func (e *events) next() ([]byte, error) {
	for {
		l, err := e.line()
		if err != nil {
			return nil, err
		}
		if data, ok := bytes.CutPrefix(l, []byte("data:")); ok {
			return bytes.TrimSpace(data), nil
		}
	}
}

// stream sorts an answer of status 200 that comes in pieces. When the text only repeats itself it stops reading: the caller then
// closes the connection, and the server stops its work. What the server would have counted at the end is then not known.
func (d *Client) stream(o *outcome, body io.Reader, q *model.Question) {
	limit := int(d.answerRoom())
	in := &events{r: bufio.NewReaderSize(body, 32<<10), limit: limit}
	var text []byte
	finish, looked := "", 0
read:
	for {
		raw, err := in.next()
		switch {
		case errors.Is(err, errLongLine):
			o.cause = "size"
			return
		case err != nil && finish != "": // the text is whole; only the count may be missing
			break read
		case err != nil:
			o.cause = "read"
			return
		case string(raw) == "[DONE]":
			break read
		}
		o.cause = "body"
		var ev struct {
			Choices deltas          `json:"choices"`
			Usage   json.RawMessage `json:"usage"`
			Error   json.RawMessage `json:"error"`
		}
		if json.Unmarshal(raw, &ev) != nil || len(ev.Choices) > 1 || len(ev.Error) > 0 && string(ev.Error) != "null" {
			return
		}
		if len(ev.Usage) > 0 && string(ev.Usage) != "null" {
			o.usage = usage(ev.Usage)
		}
		if len(ev.Choices) == 0 {
			continue
		}
		c := ev.Choices[0]
		if c.Index != 0 {
			return
		}
		if c.Delta.Refusal != nil && *c.Delta.Refusal != "" {
			finish = "content_filter"
		}
		if c.Delta.Content != nil {
			text = append(text, *c.Delta.Content...)
		}
		if len(text) > limit {
			o.cause = "size"
			return
		}
		if finish == "" {
			finish = c.FinishReason
		}
		if finish == "" && len(text)-looked >= loopStep {
			looked = len(text)
			if _, ok := loopStart(text); ok {
				finish = "length"
				break read
			}
		}
	}
	d.end(o, finish, string(text), q)
}
