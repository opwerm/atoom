// Package openai is a driver of the transcribe port that writes down speech, such as a voice message, with a Whisper model on a
// server with the OpenAI shape (POST /v1/audio/transcriptions) at home (record 0074; the rules of speech are in
// transcribe/docs/transcribe-port.md). A recording gives one segment for each stretch the server heard, with its time, and one
// language for the whole. The text is a model's, so it can hold words that were not said (engine.generated, Segment.no_speech).
//
// The driver decodes nothing: it reads the structure at the start of a file for its kind, takes ID3 tags off an MP3, Ogg or FLAC
// file and sends it. atoom.id/model holds the client (atoom.id/model/openai): the file goes to the server of the settings and nowhere else,
// no redirect is followed and no proxy is taken from the environment. No text of a transcript and no byte of a recording is logged
// or put into an error.
package openai

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"atoom.id/model"
	client "atoom.id/model/openai"
	"atoom.id/transcribe"
	transcribev1alpha1 "atoom.id/transcribe/gen/atoom/transcribe/v1alpha1"
	"atoom.id/transcribe/gen/atoom/transcribe/v1alpha1/transcribev1alpha1connect"
)

// rules is the version of what the driver itself does to a request and to an answer. A change that can change an answer changes
// it, and with it the build.
const rules = "3"

// LanguageAuto is what the whisper.cpp server takes as "find the language yourself"; its own default is English.
const LanguageAuto = "auto"

// When the server is asked how sure it is of a language it guessed, the values of [Options.LanguageConfidence]. Asking costs the
// whisper.cpp server one more run of its encoder.
const (
	ConfidenceNever = "never"
	// ConfidenceShort asks only for a recording that is known to be shorter than [shortRecording]: a short one is often heard
	// in the wrong language.
	ConfidenceShort   = "short"
	ConfidenceGuessed = "guessed"
)

// shortRecording is the window of Whisper: what it hears at once.
const shortRecording = uint64(30 * time.Second / time.Millisecond)

// The limits of a driver whose host sets none.
const (
	DefaultInputBytes = 25 << 20
	DefaultDurationMs = uint64(time.Hour / time.Millisecond)
	// DefaultMaxDurationMs is above [DefaultDurationMs]: a recording a little longer than what is kept is still taken.
	DefaultMaxDurationMs = uint64(2 * time.Hour / time.Millisecond)
	DefaultTextBytes     = 256 << 10
	DefaultWall          = 15 * time.Minute
)

// Options are the settings of the driver.
type Options struct {
	// Client is the speech server. Its Limits, Thinking, ServerShrinking, TextOnly and Price are not used.
	Client client.Options
	// Language is sent when the host names no one language the driver knows: [LanguageAuto] for the whisper.cpp server, "" to
	// send none, or a code for recordings of one language.
	Language string
	// LanguageConfidence is when the server is asked how sure it is of a language it guessed: [ConfidenceNever],
	// [ConfidenceShort] (the default) or [ConfidenceGuessed].
	LanguageConfidence string
	// InputBytes is the largest file, DurationMs the part of a recording that is kept, TextBytes the text that is kept.
	InputBytes, DurationMs, TextBytes uint64
	// MaxDurationMs is the longest recording that is sent, as far as its container says its length (WAV, FLAC, Ogg); a longer
	// one is refused. The server needs a limit of its own: a header can lie, and of MP3, MP4 and WebM the length is not read.
	MaxDurationMs uint64
	// Wall is the longest one recording may take.
	Wall time.Duration
	// Concurrency is the recordings at once. The whisper.cpp server does one after another: more than 1 only waits there.
	Concurrency uint32
}

// Driver serves the transcribe port.
type Driver struct {
	transcribev1alpha1connect.UnimplementedTranscribeServiceHandler
	speech   *client.Speech
	gate     *transcribe.Gate
	language string
	asks     string
	wall     time.Duration
	longest  uint64
	build    string
	limits   *transcribev1alpha1.Limits
	// log is the logger of the client's settings.
	log *slog.Logger
}

var _ transcribev1alpha1connect.TranscribeServiceHandler = (*Driver)(nil)

// New makes the driver. It opens no connection: the server is first reached by the first recording.
func New(o Options) (*Driver, error) {
	if o.InputBytes == 0 {
		o.InputBytes = DefaultInputBytes
	}
	if o.DurationMs == 0 {
		o.DurationMs = DefaultDurationMs
	}
	if o.MaxDurationMs == 0 {
		o.MaxDurationMs = max(DefaultMaxDurationMs, o.DurationMs)
	}
	if o.TextBytes == 0 {
		o.TextBytes = DefaultTextBytes
	}
	if o.Wall == 0 {
		o.Wall = DefaultWall
	}
	if o.LanguageConfidence == "" {
		o.LanguageConfidence = ConfidenceShort
	}
	if o.Concurrency == 0 {
		o.Concurrency = 1
	}
	switch {
	case o.InputBytes > 1<<30 || max(o.DurationMs, o.MaxDurationMs) > uint64(24*time.Hour/time.Millisecond) || o.Concurrency > 1024:
		return nil, errors.New("transcribe-openai: a limit is out of bounds")
	case o.Wall < time.Millisecond || o.Wall > 24*time.Hour:
		return nil, errors.New("transcribe-openai: the wall time is above 0 and at most a day")
	case o.Language != "" && o.Language != LanguageAuto && !known(o.Language):
		return nil, errors.New("transcribe-openai: the language is auto, empty or a code the driver knows")
	}
	if o.LanguageConfidence != ConfidenceNever && o.LanguageConfidence != ConfidenceShort && o.LanguageConfidence != ConfidenceGuessed {
		return nil, errors.New("transcribe-openai: the language confidence is never, short or guessed")
	}
	speech, err := client.NewSpeech(o.Client)
	if err != nil {
		return nil, err
	}
	info := speech.Info()
	log := o.Client.Logger
	if log == nil {
		log = slog.Default()
	}
	d := &Driver{speech: speech, log: log, language: o.Language, asks: o.LanguageConfidence, wall: o.Wall, longest: o.MaxDurationMs, limits: &transcribev1alpha1.Limits{
		InputBytes: o.InputBytes, DurationMs: o.DurationMs, TextBytes: o.TextBytes,
		WallMs: uint64(o.Wall / time.Millisecond), Concurrency: o.Concurrency,
	}}
	if d.gate, err = transcribe.NewGate(MediaTypes(), d.limits, transcribe.WithData(dataFlow(info.Data))); err != nil {
		return nil, err
	}
	made, err := json.Marshal([]any{rules, info.Build, o.Language, o.LanguageConfidence})
	if err != nil {
		return nil, fmt.Errorf("transcribe-openai: the build: %w", err)
	}
	sum := sha256.Sum256(made)
	d.build = "transcribe-openai-" + rules + "-" + hex.EncodeToString(sum[:8])
	return d, nil
}

// Handler returns the path and the handler of the service, for a server or socket.InProcess.
func (d *Driver) Handler() (string, http.Handler) {
	return transcribe.NewHandler(d, transcribe.Upload{})
}

// Capabilities says what the driver takes and where a recording goes. It asks the server nothing.
func (d *Driver) Capabilities(context.Context, *connect.Request[transcribev1alpha1.CapabilitiesRequest]) (*connect.Response[transcribev1alpha1.CapabilitiesResponse], error) {
	info := d.speech.Info()
	return connect.NewResponse(&transcribev1alpha1.CapabilitiesResponse{
		MediaTypes: MediaTypes(), Engine: engine(info.Engine), Limits: proto.CloneOf(d.limits), Build: d.build,
		Data: dataFlow(info.Data),
	}), nil
}

// Transcribe takes one recording.
func (d *Driver) Transcribe(ctx context.Context, stream *connect.ClientStream[transcribev1alpha1.TranscribeRequest]) (*connect.Response[transcribev1alpha1.TranscribeResponse], error) {
	res, err := d.gate.Do(ctx, stream, func(src *transcribev1alpha1.Source) (transcribe.Job, error) {
		return &job{d: d, src: src}, nil
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(res), nil
}

// job is one recording, held in memory until the call ends.
type job struct {
	bytes.Buffer
	d   *Driver
	src *transcribev1alpha1.Source
}

// Close drops the recording.
func (j *job) Close() error {
	j.Buffer = bytes.Buffer{}
	return nil
}

// Transcribe sends the recording to the server.
func (j *job) Transcribe(ctx context.Context) (*transcribev1alpha1.TranscribeResponse, error) {
	d, data := j.d, j.Bytes()
	// The kind the bytes have is the kind that is sent: what the host named is what it believes.
	declared := j.src.GetMediaType()
	k, data, ok := kindOf(data)
	if !ok {
		seen := "none"
		if k.mediaType != "" {
			seen = "playlist"
		}
		d.logKind(ctx, "transcribe-openai: a recording is refused for its kind", declared, seen)
		return nil, transcribe.Refuse(transcribe.ReasonKind)
	}
	ms, timed := duration(k.mediaType, data)
	if timed && ms > d.longest {
		return nil, transcribe.Refuse(transcribe.ReasonBound)
	}
	language := d.language
	if hints := j.src.GetLanguages(); len(hints) == 1 {
		if code, _, _ := strings.Cut(strings.ToLower(hints[0]), "-"); known(code) {
			language = code
		}
	}
	guessed := language == "" || language == LanguageAuto
	ask := guessed && (d.asks == ConfidenceGuessed || d.asks == ConfidenceShort && timed && ms < shortRecording)
	ctx, cancel := context.WithTimeout(ctx, d.wall)
	defer cancel()
	heard, err := d.speech.Transcribe(ctx, client.Audio{Data: data, Name: "audio." + k.extension, Language: language, LanguageProbability: ask})
	if heard.Sent && k.mediaType != declared {
		d.logKind(ctx, "transcribe-openai: a recording is sent as another kind than declared", declared, k.mediaType)
	}
	if err != nil {
		_, reason := model.Classify(err)
		var read *bool
		if refusedFile(heard.Status) {
			reason, read = d.fault(ctx, k, language, heard.Status)
		}
		if !heard.Sent {
			return nil, transcribe.Refuse(reason)
		}
		attempt := &transcribev1alpha1.Attempt{
			Engine: engine(d.speech.Info().Engine), Build: d.build, Usage: &transcribev1alpha1.Usage{}, SampleRead: read,
		}
		// A recording that used up its wall time meanwhile is slow, and no wait helps it.
		if reason == transcribe.ReasonQuota && heard.RetryAfter > 0 {
			ms := uint64(heard.RetryAfter.Milliseconds()) //nolint:gosec // above 0
			attempt.RetryAfterMs = &ms
		}
		return nil, transcribe.RefuseSent(reason, attempt)
	}
	return d.response(heard.Transcript, ask), nil
}

// logKind writes one line about the kind of a recording. It holds closed words only: the declared type is the caller's text, so
// one the driver does not take is written as "other".
func (d *Driver) logKind(ctx context.Context, message, declared, seen string) {
	if !slices.Contains(MediaTypes(), declared) {
		declared = "other"
	}
	d.log.LogAttrs(ctx, slog.LevelInfo, message, //nolint:sloglint // every caller gives a constant sentence of this package
		slog.String("declared", declared), slog.String("seen", seen))
}

// refusedFile says that a status may be about the file: 400 and 415 are the server's word that it cannot read it, and 500 is
// what the whisper.cpp server answers when its converter fails, on a damaged file as on a fault of its own.
func refusedFile(status int) bool {
	return status == http.StatusBadRequest || status == http.StatusUnsupportedMediaType || status == http.StatusInternalServerError
}

// fault is the reason for a status that may be about the file, and whether the server took a sample of silence of the same
// container, sent with the same language; nil when the sample never left, as with a refused connection or a token that cannot
// be read, whatever the reason. The README of the driver has the whole table.
//
//   - The wall time is over before the sample is read: "slow". The recording was sent and used the time, so it is a try to count.
//   - MP4 and WebM, which many servers cannot read at all, and a sample that is refused (400, 415) or fails (500): never the
//     server's fault. A file that was refused is "broken" when the sample was refused too, else "killed".
//   - Another sample that is not read: the server cannot work ("engine"), which counts against no file.
//   - The sample is read and the status is 400 or 415: it is this file ("broken").
//   - Else nothing tells the file from the server ("killed"): a limited number of tries.
func (d *Driver) fault(ctx context.Context, k kind, language string, status int) (string, *bool) {
	heard, err := d.speech.Transcribe(ctx, client.Audio{Data: silent(k.mediaType), Name: "audio." + k.extension, Language: language})
	read := err == nil
	var told *bool
	if heard.Sent {
		told = &read
	}
	switch {
	case !read && errors.Is(ctx.Err(), context.DeadlineExceeded):
		return transcribe.ReasonSlow, told
	case !read && oftenUnsupported(k.mediaType) && refusedFile(heard.Status):
		if status != http.StatusInternalServerError && heard.Status != http.StatusInternalServerError {
			return transcribe.ReasonBroken, told
		}
		return transcribe.ReasonKilled, told
	case !read:
		return transcribe.ReasonEngine, told
	case status == http.StatusInternalServerError:
		return transcribe.ReasonKilled, told
	}
	return transcribe.ReasonBroken, told
}

// millis is a time of the server, in seconds, as milliseconds. The client holds it to 0 and above and below any recording.
func millis(seconds float64) uint64 { return uint64(math.Round(seconds * 1000)) }

// probability holds an estimate of the server to 0 to 1; nil when it gave none.
func probability(p *float64, of func(float64) float64) *float64 {
	if p == nil {
		return nil
	}
	v := of(*p)
	if math.IsNaN(v) {
		return nil
	}
	v = min(max(v, 0), 1)
	return &v
}

// response is the answer for what the server heard. The server can repeat the language of an earlier recording for one in which it
// heard nothing, so a language is said only beside segments.
func (d *Driver) response(t client.Transcript, asked bool) *transcribev1alpha1.TranscribeResponse {
	limit, total := d.limits.GetDurationMs(), millis(t.Duration)
	var segments []*transcribev1alpha1.Segment
	cut := false
	for _, s := range t.Segments {
		span := &transcribev1alpha1.TimeSpan{StartMs: millis(s.Start), EndMs: millis(s.End)}
		total = max(total, span.EndMs)
		// The server heard more than is kept: a segment that starts in the part that is kept is whole.
		if span.StartMs >= limit {
			cut = true
			continue
		}
		text := strings.TrimSpace(model.Clean(s.Text))
		if text == "" {
			continue
		}
		segments = append(segments, &transcribev1alpha1.Segment{
			Text: text, Time: span,
			Confidence: probability(s.AvgLogprob, math.Exp),
			NoSpeech:   probability(s.NoSpeech, func(p float64) float64 { return p }),
		})
	}
	segments, textCut := transcribe.Cut(segments, d.limits.GetTextBytes())
	res := &transcribev1alpha1.TranscribeResponse{
		Segments: segments,
		Extent: &transcribev1alpha1.Extent{
			TotalMs: total, ReadMs: min(total, limit), InputCut: cut || total > limit, TextCut: textCut, Unread: unread(t, limit),
		},
		Engine: engine(d.speech.Info().Engine), Build: d.build, Usage: &transcribev1alpha1.Usage{},
	}
	if len(segments) > 0 {
		res.Language = code(t.Language)
		// The estimate is of the language the server found on its second look: it says nothing of another one.
		if asked && res.Language != "" && code(t.DetectedLanguage) == res.Language {
			res.LanguageConfidence = probability(t.LanguageProbability, func(p float64) float64 { return p })
		}
	}
	return res
}

// unread is what the server reports of speech with no text, nil when it reports nothing of it. As a segment, a time that starts
// in the part that is kept is whole; a later one is left out. Of more times than the port holds, the last place takes one from
// the start of the first that does not fit on its own to the end of the last: it can cover speech that was read, and hides none
// that was not.
func unread(t client.Transcript, limit uint64) *transcribev1alpha1.UnreadSpeech {
	if !t.SaysUnread {
		return nil
	}
	out := &transcribev1alpha1.UnreadSpeech{}
	for _, s := range t.Unread {
		if start := millis(s.Start); start < limit {
			out.Times = append(out.Times, &transcribev1alpha1.TimeSpan{StartMs: start, EndMs: millis(s.End)})
		}
	}
	if n := len(out.Times); n > transcribe.MaxUnread {
		out.Times[transcribe.MaxUnread-1].EndMs = out.Times[n-1].GetEndMs()
		out.Times = out.Times[:transcribe.MaxUnread]
	}
	return out
}

func engine(e model.Engine) *transcribev1alpha1.Engine {
	return &transcribev1alpha1.Engine{Name: e.Name, Version: e.Version, Model: e.Model, Service: e.Service, Generated: true}
}

func dataFlow(f model.DataFlow) *transcribev1alpha1.DataFlow {
	return &transcribev1alpha1.DataFlow{
		Reach: transcribev1alpha1.Reach(f.Reach), Destination: f.Destination, Regions: slices.Clone(f.Regions), //nolint:gosec // 1 to 3, the same values
	}
}
