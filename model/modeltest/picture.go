package modeltest

// The stand-in for a picture in the llama.cpp server's own form: GET /props and POST /embeddings. A mark in the bytes of a
// picture acts on the request that holds it, as a mark in a text does.

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
)

// noPicture is the whole message of the llama.cpp server for a picture it cannot load, and for a marker that is not its own
// (measured).
const noPicture = "Failed to load image or audio file"

// Marker is the text that stands for a picture: new at each start of a server, so another after each [Server.Restart].
func (s *Server) Marker() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return fmt.Sprintf("<__media_%d__>", s.starts)
}

// Restart is a new start of the server: it has another marker.
func (s *Server) Restart() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.starts++
}

// Asked is how many times /props was read.
func (s *Server) Asked() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.asked
}

func (s *Server) props(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.note("/props is not a GET")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	s.mu.Lock()
	s.asked++
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"modalities": map[string]any{"vision": !s.NoVision}, "media_marker": s.Marker(), "chat_template": "{{ a template }}",
	})
}

// native is the shape of the llama.cpp server's own /embeddings.
type native struct{ s *Server }

func (native) decode(_ *http.Request, body []byte) (*Seen, error) {
	var req struct {
		Content json.RawMessage `json:"content"`
	}
	bad := errors.New("openai: not a request for the vector of a text or a picture")
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, bad
	}
	var text string
	if json.Unmarshal(req.Content, &text) == nil && text != "" {
		return &Seen{Shape: "native", Parts: []Part{{Text: text}}}, nil
	}
	var picture struct {
		Prompt string   `json:"prompt_string"`
		Data   []string `json:"multimodal_data"`
	}
	if json.Unmarshal(req.Content, &picture) != nil || picture.Prompt == "" || len(picture.Data) != 1 {
		return nil, bad
	}
	data, err := base64.StdEncoding.DecodeString(picture.Data[0])
	if err != nil || len(data) == 0 {
		return nil, bad
	}
	return &Seen{Shape: "picture", Question: picture.Prompt, Parts: []Part{{Text: markPattern.FindString(string(data)), Data: data}}}, nil
}

func (n native) write(w http.ResponseWriter, r reply) {
	p := r.parts[0]
	switch {
	case r.behaviour == Loading:
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": map[string]any{
			"message": "Loading model", "type": "unavailable_error", "code": http.StatusServiceUnavailable,
		}})
		return
	case writeStatus(w, r):
		return
	case p.Data != nil && (n.s.NoVision || r.question != n.s.Marker()):
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": map[string]any{
			"code": http.StatusInternalServerError, "type": "server_error", "message": noPicture,
		}})
		return
	}
	of := p.Text
	if p.Data != nil {
		of = string(p.Data)
	}
	e := map[string]any{"index": 0, "embedding": []any{vectorValue(r.behaviour, of)}}
	switch r.behaviour {
	case NoValue:
		delete(e, "embedding")
	case NoIndex:
		delete(e, "index")
	case MissingEntry:
		writeJSON(w, http.StatusOK, []any{})
		return
	case ExtraEntry:
		writeJSON(w, http.StatusOK, []any{e, e})
		return
	}
	writeJSON(w, http.StatusOK, []any{e})
}
