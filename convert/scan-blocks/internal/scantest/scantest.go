// Package scantest is test support of the driver: pictures that carry a text in their pixels, and stand-ins that read it back, one
// for a layout server and one for a model server with the OpenAI shape. They call no model. The pictures are made here.
//
// A picture is grey blocks of 8 by 8 pixels, each one half of a byte, so that the text survives a JPEG.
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

	"atoom.id/convert/conformance"
	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
)

// Build is what the stand-in of the layout server says its build is.
const Build = "stand-in-1"

const (
	block  = 8
	across = 128 // blocks in a row: a picture is 1024 pixels wide
	// most is the most bytes of text one picture holds, within a side of 2048 pixels.
	most = across*(2048/block)/2 - 4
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

// read is the text of a picture that [pixels] made, and its size.
func read(data []byte) (string, image.Point, bool) {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return "", image.Point{}, false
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
			return string(out[4:]), b.Size(), true
		}
		high, ok := half(i)
		low, ok2 := half(i + 1)
		if !ok || !ok2 {
			return "", image.Point{}, false
		}
		out = append(out, high<<4|low)
	}
}

// Files are the conformance kit's test files of one of the two kinds of picture.
func Files(mediaType string) conformance.Files {
	if mediaType == "image/jpeg" {
		return files{mediaType, func(w io.Writer, m image.Image) error { return jpeg.Encode(w, m, &jpeg.Options{Quality: 95}) }}
	}
	return files{mediaType, png.Encode}
}

type files struct {
	mediaType string
	encode    func(io.Writer, image.Image) error
}

func (f files) picture(text string) []byte {
	var b bytes.Buffer
	if err := f.encode(&b, pixels(text)); err != nil {
		panic(err)
	}
	return b.Bytes()
}

func (f files) MediaType() string { return f.mediaType }
func (files) OnePart()            {}

func (f files) Text(texts []string) (conformance.File, error) {
	text := strings.Join(texts, "\n")
	if len(text) > most {
		text = text[:most]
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

// Server is the stand-in of both servers. A picture with text is one block, and one with none has no block.
type Server struct{}

// ServeHTTP answers POST /v1/layout and POST /v1/chat/completions.
func (Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 64<<20))
	switch {
	case err != nil:
		w.WriteHeader(http.StatusBadRequest)
	case r.URL.Path == "/v1/layout":
		text, size, ok := read(raw)
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		pieces := []any{}
		if text != "" {
			pieces = append(pieces, map[string]any{"label": "text", "boxes": [][]int{{0, 0, size.X, size.Y}}, "aligns": []string{}})
		}
		reply(w, map[string]any{"build": Build, "width": size.X, "height": size.Y, "pieces": pieces})
	case r.URL.Path == "/v1/chat/completions":
		var req struct {
			Messages []struct {
				Content []struct {
					ImageURL struct {
						URL string `json:"url"`
					} `json:"image_url"`
				} `json:"content"`
			} `json:"messages"`
		}
		if json.Unmarshal(raw, &req) != nil || len(req.Messages) != 1 || len(req.Messages[0].Content) != 2 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, data, _ := strings.Cut(req.Messages[0].Content[0].ImageURL.URL, ";base64,")
		picture, err := base64.StdEncoding.DecodeString(data)
		text, _, ok := read(picture)
		if err != nil || !ok {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		reply(w, map[string]any{
			"choices": []any{map[string]any{"index": 0, "finish_reason": "stop", "message": map[string]any{"content": text}}},
			"usage":   map[string]any{"prompt_tokens": 100, "completion_tokens": 20},
		})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v) //nolint:errchkjson // a test
}
