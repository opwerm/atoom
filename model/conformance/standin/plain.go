package standin

import (
	"encoding/json"
	"errors"
	"net/http"
)

// PlainPath is the path of the plain shape, the smallest one there is: it exists for the kit's own test driver.
const PlainPath = "/plain"

// PlainRequest is a request of the plain shape.
type PlainRequest struct {
	Model     string      `json:"model"`
	System    []string    `json:"system,omitempty"`
	Parts     []PlainPart `json:"parts"`
	Schema    string      `json:"schema,omitempty"`
	MaxTokens uint64      `json:"max_tokens"`
	Tools     bool        `json:"tools,omitempty"`
}

// PlainPart is a text or a picture.
type PlainPart struct {
	Text      string `json:"text,omitempty"`
	MediaType string `json:"media_type,omitempty"`
	Data      []byte `json:"data,omitempty"`
}

// PlainResponse is an answer of the plain shape. Stop is "end", "length", "filtered", "refused" or something new.
type PlainResponse struct {
	Text            string  `json:"text"`
	Stop            string  `json:"stop"`
	InputTokens     *uint64 `json:"input_tokens,omitempty"`
	OutputTokens    *uint64 `json:"output_tokens,omitempty"`
	ReasoningTokens *uint64 `json:"reasoning_tokens,omitempty"`
}

type plain struct{}

func (plain) decode(_ *http.Request, body []byte) (*Seen, error) {
	var req PlainRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, errors.New("plain: not a request")
	}
	s := &Seen{Shape: "plain", Model: req.Model, System: req.System, Schema: req.Schema, MaxTokens: req.MaxTokens, Tools: req.Tools}
	for _, p := range req.Parts {
		s.Parts = append(s.Parts, Part(p))
	}
	return s, nil
}

func (plain) write(w http.ResponseWriter, r reply) {
	if writeStatus(w, r) {
		return
	}
	n := func(v uint64) *uint64 { return &v }
	res := PlainResponse{Text: r.content, Stop: "end", InputTokens: n(InputTokens), OutputTokens: n(OutputTokens)}
	switch r.behaviour {
	case Reasoned:
		res.ReasoningTokens = n(ReasoningTokens)
	case NoUsage:
		res.InputTokens, res.OutputTokens = nil, nil
	case Cut:
		res.Stop = "length"
	case CutThinking:
		res.Stop, res.Text = "length", ""
	case Filtered:
		res.Stop, res.Text = "filtered", ""
	case Refused:
		res.Stop, res.Text = "refused", ""
	case UnknownStop:
		res.Stop = "something_new"
	}
	writeJSON(w, http.StatusOK, res)
}
