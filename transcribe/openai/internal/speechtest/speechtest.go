// Package speechtest is test support of the driver: files that carry a text where a recording has its sound, and a stand-in for a
// speech server with the OpenAI shape that reads it back. It calls no model, and no file of it holds real speech.
//
// Each part of the text, split at the byte 0x1e, is a segment of one second. A text that starts with "!" and the name of a
// behaviour makes the stand-in do that instead. As the Whisper server does, the stand-in repeats the language of the recording
// before for one in which nothing is said.
package speechtest

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"atoom.id/transcribe/conformance"
	transcribev1alpha1 "atoom.id/transcribe/gen/atoom/transcribe/v1alpha1"
)

// Separator splits a text into segments.
const Separator = "\x1e"

// magic is what a file of each media type starts with: enough structure to be taken for that kind. The length of the text and
// the text follow.
var magic = map[string]string{
	"audio/ogg":  "OggS\x00\x02" + strings.Repeat("\x00", 21),
	"audio/mpeg": frame + frame,
	"audio/flac": "fLaC\x00\x00\x00\x22" + strings.Repeat("\x00", 34),
	"audio/mp4":  "\x00\x00\x00\x10ftypM4A \x00\x00\x00\x00",
	"audio/webm": "\x1a\x45\xdf\xa3\x87\x42\x82\x84webm",
}

// frame is one MPEG-1 layer III frame of silence, 128 kbit/s at 44.1 kHz: 417 bytes.
var frame = "\xff\xfb\x90\x00" + strings.Repeat("\x00", 413)

// head is the length of the structure and the length of the text.
func head(mediaType string) int {
	if mediaType == "audio/wav" {
		return 44
	}
	return len(magic[mediaType]) + 4
}

// File is a file of the media type that holds text.
func File(mediaType, text string) []byte {
	if mediaType == "audio/wav" {
		b := []byte("RIFF")
		b = binary.LittleEndian.AppendUint32(b, uint32(36+len(text))) //nolint:gosec // a test's text
		b = append(b, "WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x80\x3e\x00\x00\x00\x7d\x00\x00\x02\x00\x10\x00data"...)
		b = binary.LittleEndian.AppendUint32(b, uint32(len(text))) //nolint:gosec // as above
		return append(b, text...)
	}
	b := binary.BigEndian.AppendUint32([]byte(magic[mediaType]), uint32(len(text))) //nolint:gosec // as above
	return append(b, text...)
}

// read is the text of a file that [File] made; false for a file that is damaged.
func read(data []byte) (string, bool) {
	// The samples of silence a driver sends to see that the server works.
	if bytes.HasPrefix(data, []byte("OggS")) && bytes.Contains(data, []byte("OpusHead")) {
		return "", true
	}
	if bytes.HasPrefix(data, []byte("\xff\xfb\x90\xc4")) { // the sample of MP3
		return "", true
	}
	var start int
	var size uint32
	switch {
	case bytes.HasPrefix(data, []byte("RIFF")) && len(data) >= 44:
		start, size = 44, binary.LittleEndian.Uint32(data[40:])
		if len(data) == start+int(size) && len(bytes.Trim(data[start:], "\x00")) == 0 {
			return "", true
		}
	default:
		for _, m := range magic {
			if bytes.HasPrefix(data, []byte(m)) && len(data) >= len(m)+4 {
				start, size = len(m)+4, binary.BigEndian.Uint32(data[len(m):])
			}
		}
	}
	if start == 0 || uint64(len(data)) != uint64(start)+uint64(size) {
		return "", false
	}
	return string(data[start:]), true
}

// Files are the kit's test recordings of one media type.
func Files(mediaType string) conformance.Files { return files(mediaType) }

type files string

func (f files) MediaType() string { return string(f) }

func (f files) Text(texts []string) (conformance.File, error) {
	out := conformance.File{Data: File(string(f), strings.Join(texts, Separator))}
	for i := range texts {
		start := uint64(i) * 1000
		out.Times = append(out.Times, &transcribev1alpha1.TimeSpan{StartMs: start, EndMs: start + 1000})
	}
	return out, nil
}

func (f files) Blank() ([]byte, error) { return File(string(f), ""), nil }

// sampled says that the driver has a sample of silence of the container, so that it can tell a damaged file from a sick server.
// Of the others a damaged file of the kit is one whose start is damaged, which the driver refuses as of another kind.
func (f files) sampled() bool { return f == "audio/wav" || f == "audio/ogg" || f == "audio/mpeg" }

func (f files) Truncated(marker string) ([]byte, error) {
	whole := File(string(f), marker+strings.Repeat(" ", 100))
	if !f.sampled() {
		return whole[:6], nil
	}
	return whole[:len(whole)-50], nil
}

func (f files) Garbled(marker string) ([]byte, error) {
	start := File(string(f), marker)[:head(string(f))]
	if !f.sampled() {
		start = start[:6]
	}
	return append(append(start, marker...), bytes.Repeat([]byte{0x9c, 0x01, 0x00, 0xf0}, 64)...), nil
}

// Request is what the stand-in got.
type Request struct {
	Path, Name    string
	Model, Format string
	Language      string
	HasLanguage   bool
	// Probabilities is the field that asks for the probability of the language: "false" to be given it.
	Probabilities  string
	Text           string // read back from the file
	Size           int
	ContentIsAFile bool
}

// Server is the stand-in.
type Server struct {
	// NoConverter is a server that cannot read Opus, Ogg, MP4 or WebM, as the whisper.cpp server without its conversion.
	NoConverter bool

	mu   sync.Mutex
	seen []Request
	// heard is the language of the last recording in which something was said.
	heard string
}

// Seen are the requests so far.
func (s *Server) Seen() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request(nil), s.seen...)
}

// ServeHTTP answers POST /v1/audio/transcriptions.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<20)
	if r.URL.Path != "/v1/audio/transcriptions" || r.ParseMultipartForm(32<<20) != nil { //nolint:gosec // bounded above
		w.WriteHeader(http.StatusNotFound)
		return
	}
	f, header, err := r.FormFile("file")
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(f)
	if err != nil {
		return
	}
	_, has := r.MultipartForm.Value["language"]
	seen := Request{
		Path: r.URL.Path, Name: header.Filename, Model: r.FormValue("model"), Format: r.FormValue("response_format"),
		Language: r.FormValue("language"), HasLanguage: has, Probabilities: r.FormValue("no_language_probabilities"), Size: len(data),
	}
	text, ok := read(data)
	if s.NoConverter && (bytes.HasPrefix(data, []byte("OggS")) || bytes.HasPrefix(data, []byte("\x1a\x45\xdf\xa3"))) {
		ok = false
	}
	seen.Text, seen.ContentIsAFile = text, ok
	s.mu.Lock()
	s.seen = append(s.seen, seen)
	if ok && strings.TrimSpace(text) != "" {
		s.heard = "dutch"
		if strings.HasPrefix(text, "!english ") {
			s.heard = "english"
		}
	}
	language := s.heard
	s.mu.Unlock()
	if !ok {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"failed to read audio data"}`)
		return
	}
	if language == "" {
		language = "dutch"
	}
	answer(w, r, text, language)
}

func answer(w http.ResponseWriter, r *http.Request, text, language string) {
	behaviour, rest, _ := strings.Cut(text, " ")
	switch behaviour {
	case "!429", "!401", "!503", "!502", "!500", "!400", "!415":
		w.WriteHeader(map[string]int{"!429": 429, "!401": 401, "!503": 503, "!502": 502, "!500": 500, "!400": 400, "!415": 415}[behaviour])
		_, _ = io.WriteString(w, `{"error":"`+rest+`"}`)
		return
	case "!dies":
		// The connection closes with no answer, as of a server that died.
		if c, _, err := http.NewResponseController(w).Hijack(); err == nil {
			_ = c.Close()
		}
		return
	case "!garbage":
		_, _ = io.WriteString(w, "<html>"+rest)
		return
	case "!redirect":
		http.Redirect(w, r, "/elsewhere", http.StatusTemporaryRedirect)
		return
	case "!stall":
		select {
		case <-r.Context().Done():
		case <-time.After(time.Minute):
		}
		return
	}
	segments := []map[string]any{}
	n := 0
	if text != "" {
		for i, part := range strings.Split(text, Separator) {
			segments = append(segments, map[string]any{
				"id": i, "start": float64(i), "end": float64(i + 1), "text": " " + part, "avg_logprob": -0.5, "no_speech_prob": 0.25,
			})
			n++
		}
	}
	out := map[string]any{
		"task": "transcribe", "language": language, "duration": float64(max(n, 1)), "text": "the whole text is not read",
		"segments": segments,
	}
	// As the whisper.cpp server: the probability of the language only when the request does not turn it off.
	if r.FormValue("no_language_probabilities") == "false" {
		detected := language
		if behaviour == "!otherlanguage" {
			detected = "english"
		}
		out["detected_language"], out["detected_language_probability"] = detected, 0.75
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out) //nolint:errchkjson // a test
}
