// Package scantest is test support of the driver: pictures that carry a text in their pixels, and a stand-in for a model server
// with the OpenAI shape that reads it back. It calls no model. The pictures are made here; none is of a third party.
//
// A picture is grey blocks of 8 by 8 pixels, each one half of a byte, so that the text survives the re-encoding the driver does, as
// JPEG too. A text that starts with "!" and the name of a behaviour makes the stand-in do that instead.
package scantest

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"atoom.id/convert/conformance"
	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
)

const (
	block  = 8
	across = 128 // blocks in a row: a picture is 1024 pixels wide
	// Most is the most bytes of text one picture holds, within a side of 2048 pixels.
	Most = across*(2048/block)/2 - 4
)

func pixels(text string) image.Image {
	data := binary.BigEndian.AppendUint32(nil, uint32(len(text))) //nolint:gosec // a test's text
	data = append(data, text...)
	rows := max((2*len(data)+across-1)/across, 1)
	img := image.NewGray(image.Rect(0, 0, across*block, rows*block))
	for i := range 2 * len(data) {
		half := data[i/2] >> 4
		if i%2 == 1 {
			half = data[i/2] & 0x0f
		}
		x, y := i%across*block, i/across*block
		for dy := range block {
			for dx := range block {
				img.SetGray(x+dx, y+dy, color.Gray{Y: half*16 + 8})
			}
		}
	}
	return img
}

// read is the text of a picture that [pixels] made.
func read(data []byte) (string, bool) {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return "", false
	}
	b := img.Bounds()
	half := func(i int) (byte, bool) {
		x, y := b.Min.X+i%across*block+block/2, b.Min.Y+i/across*block+block/2
		if x >= b.Max.X || y >= b.Max.Y {
			return 0, false
		}
		g := color.GrayModel.Convert(img.At(x, y)).(color.Gray) //nolint:forcetypeassert // the model's own type
		return g.Y / 16, true
	}
	var out []byte
	for i := 0; ; i += 2 {
		if len(out) >= 4 && uint64(len(out)) >= 4+uint64(binary.BigEndian.Uint32(out)) {
			return string(out[4:]), true
		}
		high, ok := half(i)
		low, ok2 := half(i + 1)
		if !ok || !ok2 {
			return "", false
		}
		out = append(out, high<<4|low)
	}
}

// PNG is a picture that holds text.
func PNG(text string) []byte {
	var b bytes.Buffer
	if err := png.Encode(&b, pixels(text)); err != nil {
		panic(err)
	}
	return b.Bytes()
}

// JPEG is a picture that holds text.
func JPEG(text string) []byte {
	var b bytes.Buffer
	if err := jpeg.Encode(&b, pixels(text), &jpeg.Options{Quality: 95}); err != nil {
		panic(err)
	}
	return b.Bytes()
}

// Files are the kit's test files of one of the two kinds of picture.
func Files(mediaType string) conformance.Files {
	if mediaType == "image/jpeg" {
		return files{mediaType, JPEG}
	}
	return files{mediaType, PNG}
}

type files struct {
	mediaType string
	picture   func(string) []byte
}

func (f files) MediaType() string { return f.mediaType }
func (files) OnePart()            {}

func (f files) Text(texts []string) (conformance.File, error) {
	text := strings.Join(texts, "\n")
	if len(text) > Most {
		text = text[:Most]
	}
	return conformance.File{
		Data:   f.picture(text),
		Places: []*convertv1alpha1.Piece{{Place: &convertv1alpha1.Piece_Page{Page: 1}}},
	}, nil
}

func (f files) Blank() ([]byte, error) { return f.picture(""), nil }

func (f files) Truncated(marker string) ([]byte, error) {
	whole := f.picture(marker)
	return whole[:len(whole)/2], nil
}

func (f files) Garbled(marker string) ([]byte, error) {
	start := f.picture(marker)[:4]
	return append(append(start, marker...), bytes.Repeat([]byte{0x9c, 0x01, 0x00, 0xf0}, 64)...), nil
}

func (files) Encrypted(string) ([]byte, error) { return nil, nil }

// Request is what the stand-in got.
type Request struct {
	System    string
	Parts     int
	MediaType string
	Text      string // read back from the picture
	MaxTokens uint64
	Stream    bool // the answer was asked for in pieces
}

// Server is the stand-in.
type Server struct {
	mu   sync.Mutex
	seen []Request
}

// Seen are the requests so far.
func (s *Server) Seen() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request(nil), s.seen...)
}

// ServeHTTP answers POST /v1/chat/completions.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		MaxTokens uint64 `json:"max_tokens"`
		Stream    bool   `json:"stream"`
		Messages  []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 64<<20))
	if err != nil || r.URL.Path != "/v1/chat/completions" || json.Unmarshal(raw, &req) != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	seen := Request{MaxTokens: req.MaxTokens, Stream: req.Stream}
	for _, m := range req.Messages {
		if m.Role == "system" {
			_ = json.Unmarshal(m.Content, &seen.System)
			continue
		}
		var parts []struct {
			ImageURL struct {
				URL string `json:"url"`
			} `json:"image_url"`
		}
		_ = json.Unmarshal(m.Content, &parts)
		seen.Parts = len(parts)
		if len(parts) == 1 {
			head, data, _ := strings.Cut(parts[0].ImageURL.URL, ";base64,")
			seen.MediaType = strings.TrimPrefix(head, "data:")
			picture, err := base64.StdEncoding.DecodeString(data)
			var ok bool
			if seen.Text, ok = read(picture); err != nil || !ok {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
		}
	}
	s.mu.Lock()
	s.seen = append(s.seen, seen)
	s.mu.Unlock()
	answer(w, r, seen.Text, seen.Stream)
}

func answer(w http.ResponseWriter, r *http.Request, text string, stream bool) {
	message := map[string]any{"role": "assistant", "content": text}
	finish := "stop"
	if text == "" {
		message["content"] = "NONE"
	}
	behaviour, rest, _ := strings.Cut(text, " ")
	switch behaviour {
	case "!cut":
		finish, message["content"] = "length", rest
	case "!loop":
		finish, message["content"] = "length", rest+strings.Repeat("the same line again\n", 500)
	case "!filtered":
		finish, message["content"] = "content_filter", ""
	case "!empty":
		message["content"] = ""
	case "!429", "!401", "!503", "!500":
		code := map[string]int{"!429": 429, "!401": 401, "!503": 503, "!500": 500}[behaviour]
		if code == 429 {
			w.Header().Set("Retry-After", "7")
		}
		w.WriteHeader(code)
		_, _ = io.WriteString(w, `{"error":{"message":"`+rest+`"}}`)
		return
	case "!dies":
		// The connection closes with no answer, as of a server that died.
		if c, _, err := http.NewResponseController(w).Hijack(); err == nil {
			_ = c.Close()
		}
		return
	case "!stall":
		select {
		case <-r.Context().Done():
		case <-time.After(time.Minute):
		}
		return
	}
	usage := map[string]any{"prompt_tokens": 100, "completion_tokens": 20}
	if !stream {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{ //nolint:errchkjson // a test
			"object":  "chat.completion",
			"choices": []any{map[string]any{"index": 0, "finish_reason": finish, "message": message}},
			"usage":   usage,
		})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	content, _ := message["content"].(string)
	for _, line := range strings.SplitAfter(content, "\n") {
		piece(w, map[string]any{"choices": []any{map[string]any{"index": 0, "finish_reason": nil, "delta": map[string]any{"content": line}}}})
	}
	piece(w, map[string]any{"choices": []any{map[string]any{"index": 0, "finish_reason": finish, "delta": map[string]any{}}}})
	piece(w, map[string]any{"choices": []any{}, "usage": usage})
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
}

func piece(w http.ResponseWriter, v map[string]any) {
	raw, _ := json.Marshal(v) //nolint:errchkjson // a test
	_, _ = io.WriteString(w, "data: "+string(raw)+"\n\n")
	_ = http.NewResponseController(w).Flush()
}
