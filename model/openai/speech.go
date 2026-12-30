package openai

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"mime/multipart"
	"net/http"
	"net/http/httptrace"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"atoom.id/model"
)

// speechRules is the version of what the client itself does to a request for a transcript and to its answer.
const speechRules = "2"

// maxTranscriptBytes is the most that is read of a transcript: the verbose answer of a server names every token.
const maxTranscriptBytes = 64 << 20

// Speech asks one server with the OpenAI shape for the transcript of audio, such as the whisper.cpp server. It has the walls of
// [Client]: one request once, no redirect, no proxy, no connection beyond the address of the settings.
type Speech struct{ c *Client }

// NewSpeech makes it from the settings of a client. It adds /v1/audio/transcriptions, or /audio/transcriptions to an address that
// ends in /v1. Limits, Thinking, ServerShrinking and Price are not used. It opens no connection.
func NewSpeech(o Options) (*Speech, error) {
	o.TextOnly, o.Limits, o.Thinking, o.ServerShrinking, o.Price = true, nil, ThinkingServer, "", nil
	o, err := o.withDefaults()
	if err != nil {
		return nil, err
	}
	e, err := o.endpoint()
	if err != nil {
		return nil, err
	}
	e.url = strings.TrimSuffix(e.url, "/chat/completions") + "/audio/transcriptions"
	if o.TokenFile != "" {
		if _, err := readToken(o.TokenFile); err != nil {
			return nil, err
		}
	}
	c := &Client{o: o, endpoint: e, client: client(e)}
	made, err := json.Marshal([]any{speechRules, o.EngineName, o.EngineVersion, o.Model, o.ModelVersion, o.Temperature})
	if err != nil {
		return nil, fmt.Errorf("openai: the build: %w", err)
	}
	sum := sha256.Sum256(made)
	c.build = "speech-" + speechRules + "-" + hex.EncodeToString(sum[:8])
	return &Speech{c}, nil
}

// Info says which model is asked and where the audio goes. It asks the server nothing.
func (s *Speech) Info() Info {
	o := s.c.o
	return Info{
		Engine: s.c.engine(""), Build: s.c.build,
		Data: model.DataFlow{Reach: o.Reach, Destination: s.c.endpoint.destination, Regions: slices.Clone(o.Regions)},
	}
}

// Audio is one recording to transcribe.
type Audio struct {
	Data []byte
	// Name is the file name the server is given, such as "audio.ogg". It says the kind and holds nothing of the host's.
	Name string
	// Language is the code of the recording's language, as the server takes it; "" sends none.
	Language string
	// LanguageProbability asks the server how sure it is of the language it found. The whisper.cpp server runs its encoder once
	// more for it.
	LanguageProbability bool
}

// Segment is a stretch of a transcript. The times are in seconds from the start of the recording.
type Segment struct {
	Start, End float64
	Text       string
	// The mean log probability of the tokens and the probability that nobody spoke, when the server says.
	AvgLogprob, NoSpeech *float64
}

// Span is a part of a recording, in seconds from its start.
type Span struct{ Start, End float64 }

// Transcript is what the server heard.
type Transcript struct {
	Segments []Segment
	// Unread is where the server heard speech and has no text for it (the field "unread" of its answer), in order, without
	// overlap and within Duration. SaysUnread says that the answer had the field: then an empty Unread means that the server
	// knows of no lost speech. Without it, nothing is known.
	Unread     []Span
	SaysUnread bool
	Duration   float64 // of the recording, in seconds; 0 when the server does not say
	Language   string  // as the server names it: a code or an English name
	// DetectedLanguage is the language the server found when asked how sure it is, and LanguageProbability its estimate for that
	// language; "" and nil when it does not say. It need not be Language.
	DetectedLanguage    string
	LanguageProbability *float64
}

// Heard is what a [Speech.Transcribe] gives, with or without an error.
type Heard struct {
	Transcript Transcript
	Status     int  // the HTTP status, 0 when there was no answer
	Sent       bool // the recording left the client for the server
	// RetryAfter is how long the server asks to wait, with the reason quota; 0 when it does not say.
	RetryAfter time.Duration
}

// Transcribe asks for the transcript of one recording: one request, no retry. An error is a refusal made with [model.Refuse]
// (engine, killed, quota, denied, slow or bound), with no attempt. When Status says that the server would not take the file (400,
// 415 or 500), the reason is killed: the caller, who can send a sample, may know better.
func (s *Speech) Transcribe(ctx context.Context, a Audio) (Heard, error) {
	var h Heard
	fail := func(reason, cause string, start time.Time) (Heard, error) {
		if h.Sent && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			reason = model.ReasonSlow
		}
		s.log(ctx, reason, cause, h, len(a.Data), start)
		return h, model.Refuse(reason, nil)
	}
	start := time.Now()
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	file, err := w.CreateFormFile("file", a.Name)
	if err != nil {
		return fail(model.ReasonKilled, "request", start)
	}
	if _, err := file.Write(a.Data); err != nil {
		return fail(model.ReasonKilled, "request", start)
	}
	fields := [][2]string{{"model", s.c.o.Model}, {"response_format", "verbose_json"}, {"temperature", fmt.Sprint(s.c.o.Temperature)}}
	// The whisper.cpp server answers verbose_json with its segments cut at 60 characters, also inside a word, unless it is told
	// to give no time for each token. A server that does not know the field leaves it.
	fields = append(fields, [2]string{"token_timestamps", "false"},
		// The whisper.cpp server computes the probabilities of the languages unless it is told not to.
		[2]string{"no_language_probabilities", strconv.FormatBool(!a.LanguageProbability)})
	if a.Language != "" {
		fields = append(fields, [2]string{"language", a.Language})
	}
	for _, f := range fields {
		if err := w.WriteField(f[0], f[1]); err != nil {
			return fail(model.ReasonKilled, "request", start)
		}
	}
	if err := w.Close(); err != nil {
		return fail(model.ReasonKilled, "request", start)
	}
	token, err := s.c.token(ctx)
	if err != nil {
		return fail(s.c.noToken(), "token", start)
	}

	var wrote atomic.Bool
	tctx := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteHeaders: func() { wrote.Store(true) }})
	req, err := http.NewRequestWithContext(tctx, http.MethodPost, s.c.endpoint.url, bytes.NewReader(body.Bytes()))
	if err != nil {
		return fail(model.ReasonKilled, "request", start)
	}
	req.GetBody = nil // never sent again
	req.Header.Set("Content-Type", w.FormDataContentType())
	req.Header.Set("Accept", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := s.c.client.Do(req)
	if err != nil {
		h.Sent = wrote.Load()
		return fail(broken(h.Sent), "connection", start)
	}
	defer func() { _ = res.Body.Close() }()
	h.Sent, h.Status = true, res.StatusCode
	switch res.StatusCode {
	case http.StatusOK:
	case http.StatusTooManyRequests:
		h.RetryAfter = retryAfter(res.Header.Get("Retry-After"), time.Now())
		return fail(model.ReasonQuota, "status", start)
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		return fail(model.ReasonDenied, "status", start)
	case http.StatusRequestEntityTooLarge:
		return fail(model.ReasonBound, "status", start)
	case http.StatusRequestTimeout:
		return fail(model.ReasonSlow, "status", start)
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return fail(model.ReasonEngine, "status", start)
	default:
		return fail(model.ReasonKilled, "status", start)
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxTranscriptBytes+1))
	switch {
	case err != nil:
		return fail(model.ReasonKilled, "read", start)
	case len(raw) > maxTranscriptBytes:
		return fail(model.ReasonKilled, "size", start)
	}
	t, ok := transcript(raw)
	if !ok {
		return fail(model.ReasonKilled, "body", start)
	}
	h.Transcript = t
	s.log(ctx, "ok", "", h, len(a.Data), start)
	return h, nil
}

type segment struct {
	Start        float64  `json:"start"`
	End          float64  `json:"end"`
	Text         string   `json:"text"`
	AvgLogprob   *float64 `json:"avg_logprob"`
	NoSpeechProb *float64 `json:"no_speech_prob"`
}

type segments []segment

// UnmarshalJSON decodes at most maxSegments.
func (s *segments) UnmarshalJSON(raw []byte) error {
	return decodeAtMost(raw, (*[]segment)(s), maxSegments)
}

type unreadSpan struct {
	Start *float64 `json:"start"`
	End   *float64 `json:"end"`
}

type unreadSpans []unreadSpan

// UnmarshalJSON decodes at most maxSegments: a server lists a time for each break in the speech, so there can be about as many.
func (u *unreadSpans) UnmarshalJSON(raw []byte) error {
	return decodeAtMost(raw, (*[]unreadSpan)(u), maxSegments)
}

// spans is the list, when every entry has both times, starts at 0 or after the one before it, ends after it starts and ends
// within duration. A list that does not is not corrected: nobody could say what was lost.
func (u unreadSpans) spans(duration float64) ([]Span, bool) {
	var out []Span
	last := 0.0
	for _, s := range u {
		if s.Start == nil || s.End == nil || !(*s.Start >= last && *s.End > *s.Start && *s.End <= duration) {
			return nil, false
		}
		out, last = append(out, Span{Start: *s.Start, End: *s.End}), *s.End
	}
	return out, true
}

// transcript reads a verbose_json answer. The field with the whole text is not read: the segments are the text.
func transcript(raw []byte) (Transcript, bool) {
	var res struct {
		Duration float64      `json:"duration"`
		Language string       `json:"language"`
		Segments *segments    `json:"segments"`
		Unread   *unreadSpans `json:"unread"`
		Detected string       `json:"detected_language"`
		Sure     *float64     `json:"detected_language_probability"`
	}
	if json.Unmarshal(raw, &res) != nil || res.Segments == nil {
		return Transcript{}, false
	}
	// A time beyond any recording is none.
	seconds := func(f float64) float64 {
		if !(f > 0) {
			return 0
		}
		return min(f, math.MaxInt32)
	}
	t := Transcript{
		Duration: seconds(res.Duration), Language: res.Language, DetectedLanguage: res.Detected, LanguageProbability: res.Sure,
	}
	for _, g := range *res.Segments {
		start := seconds(g.Start)
		t.Segments = append(t.Segments, Segment{
			Start: start, End: max(seconds(g.End), start), Text: g.Text, AvgLogprob: g.AvgLogprob, NoSpeech: g.NoSpeechProb,
		})
	}
	if res.Unread != nil {
		var ok bool
		if t.Unread, ok = res.Unread.spans(t.Duration); !ok {
			return Transcript{}, false
		}
		t.SaysUnread = true
	}
	return t, true
}

func (s *Speech) log(ctx context.Context, outcome, failedAt string, h Heard, sent int, start time.Time) {
	if errors.Is(ctx.Err(), context.Canceled) {
		outcome = "cancelled"
	}
	s.c.o.Logger.LogAttrs(ctx, slog.LevelInfo, "model: a transcription",
		slog.String("outcome", outcome), slog.Bool("sent", h.Sent), slog.Int("status", h.Status), slog.String("failed_at", failedAt),
		slog.Int("audio_bytes", sent), slog.Int("segments", len(h.Transcript.Segments)), slog.Int64("ms", time.Since(start).Milliseconds()))
}
