package modeltest

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
)

// openAI is the chat-completions shape of llama.cpp, vLLM and others.
type openAI struct{}

type openAIRequest struct {
	Model    string `json:"model"`
	Messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
	MaxTokens      uint64 `json:"max_tokens"`
	ResponseFormat *struct {
		Type       string `json:"type"`
		JSONSchema struct {
			Name   string          `json:"name"`
			Schema json.RawMessage `json:"schema"`
		} `json:"json_schema"`
	} `json:"response_format"`
	Stream        bool `json:"stream"`
	StreamOptions struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
	Tools     json.RawMessage `json:"tools"`
	Functions json.RawMessage `json:"functions"`
}

func (openAI) decode(r *http.Request, body []byte) (*Seen, error) {
	var req openAIRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, errors.New("openai: not a request")
	}
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		return nil, errors.New("openai: no JSON content type")
	}
	s := &Seen{Shape: "openai", Model: req.Model, MaxTokens: req.MaxTokens, Tools: req.Tools != nil || req.Functions != nil}
	if s.Stream = req.Stream; s.Stream != req.StreamOptions.IncludeUsage {
		return nil, errors.New("openai: a stream without the count of its tokens")
	}
	if f := req.ResponseFormat; f != nil {
		if f.Type != "json_schema" || f.JSONSchema.Name == "" {
			return nil, errors.New("openai: a response_format that is no json_schema")
		}
		var b bytes.Buffer
		if json.Compact(&b, f.JSONSchema.Schema) != nil {
			return nil, errors.New("openai: a schema that is not JSON")
		}
		s.Schema = b.String()
	}
	for _, m := range req.Messages {
		var text string
		var parts []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			ImageURL struct {
				URL string `json:"url"`
			} `json:"image_url"`
		}
		switch {
		case m.Role == "system" && json.Unmarshal(m.Content, &text) == nil:
			s.System = append(s.System, text)
		case m.Role == "user" && json.Unmarshal(m.Content, &parts) == nil:
			for _, p := range parts {
				switch p.Type {
				case "text":
					s.Parts = append(s.Parts, Part{Text: p.Text})
				case "image_url":
					head, data, ok := strings.Cut(p.ImageURL.URL, ";base64,")
					mediaType, isData := strings.CutPrefix(head, "data:")
					raw, err := base64.StdEncoding.DecodeString(data)
					if !ok || !isData || err != nil {
						return nil, errors.New("openai: a picture that is no data URL")
					}
					s.Parts = append(s.Parts, Part{MediaType: mediaType, Data: raw})
				default:
					return nil, errors.New("openai: an unknown part")
				}
			}
		default:
			return nil, errors.New("openai: an unexpected message")
		}
	}
	return s, nil
}

func (openAI) write(w http.ResponseWriter, r reply) {
	if writeStatus(w, r) {
		return
	}
	message := map[string]any{"role": "assistant", "content": r.content}
	finish := "stop"
	usage := map[string]any{"prompt_tokens": InputTokens, "completion_tokens": OutputTokens}
	switch r.behaviour {
	case Reasoned:
		usage["completion_tokens_details"] = map[string]any{"reasoning_tokens": ReasoningTokens}
		message["reasoning_content"] = "thought: " + r.echo
	case Cut:
		finish = "length"
	case CutThinking:
		finish, message["content"], message["reasoning_content"] = "length", "", "thought: "+r.echo
	case Filtered:
		finish, message["content"] = "content_filter", ""
	case Refused:
		message["content"], message["refusal"] = nil, "I will not: "+r.echo
	case UnknownStop:
		finish = "something_new"
	}
	if r.stream {
		writeStream(w, message, finish, usage, r.behaviour != NoUsage)
		return
	}
	out := map[string]any{
		"object":  "chat.completion",
		"choices": []any{map[string]any{"index": 0, "finish_reason": finish, "message": message}},
	}
	if r.behaviour != NoUsage {
		out["usage"] = usage
	}
	writeJSON(w, http.StatusOK, out)
}

// event writes one event of a stream, and says whether the caller is still there.
func event(w http.ResponseWriter, v any) bool {
	raw, err := json.Marshal(v)
	if err != nil {
		return false
	}
	if _, err := w.Write(append(append([]byte("data: "), raw...), "\n\n"...)); err != nil {
		return false
	}
	return http.NewResponseController(w).Flush() == nil
}

func pieceOf(delta map[string]any, finish any) map[string]any {
	return map[string]any{
		"object": "chat.completion.chunk", "choices": []any{map[string]any{"index": 0, "finish_reason": finish, "delta": delta}},
	}
}

// writeStream writes an answer in pieces of a few characters, as llama.cpp does: the role alone, the content, the ending, the count
// of the tokens in an event with no choice, and [DONE].
func writeStream(w http.ResponseWriter, message map[string]any, finish string, usage map[string]any, count bool) {
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = io.WriteString(w, ": a comment\n\n")
	event(w, pieceOf(map[string]any{"role": "assistant", "content": nil}, nil))
	for _, field := range []string{"reasoning_content", "content", "refusal"} {
		text, _ := message[field].(string)
		size := max(5, len([]rune(text))/1000)
		for rest := []rune(text); len(rest) > 0; {
			n := min(size, len(rest))
			event(w, pieceOf(map[string]any{field: string(rest[:n])}, nil))
			rest = rest[n:]
		}
	}
	event(w, pieceOf(map[string]any{}, finish))
	if count {
		event(w, map[string]any{"object": "chat.completion.chunk", "choices": []any{}, "usage": usage})
	}
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
}

// loop writes start and then the same line again and again. It says whether the caller went away.
func loop(ctx context.Context, w http.ResponseWriter, start string) bool {
	w.Header().Set("Content-Type", "text/event-stream")
	for i, text := 0, start; i < LoopMost; i, text = i+1, LoopLine {
		if !event(w, pieceOf(map[string]any{"content": text}, nil)) || ctx.Err() != nil {
			return true
		}
	}
	event(w, pieceOf(map[string]any{}, "length"))
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	return false
}
