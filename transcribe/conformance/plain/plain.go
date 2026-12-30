// Package plain is a driver of the transcribe port for TESTS ONLY. It reads a text format that was invented for the conformance kit
// (conformance.Plain), in memory, with no engine and no audio. Do not use it for a recording that matters: it exists to run every
// case of the kit, to show how a driver uses the gate, and to give a host's tests a driver with no dependency.
//
// The format is lines ending in a line feed: "plain1", then any number of stretches of speech, each one second long, as lines
// "say WORDS" closed by the line "stop", then "end" as the last line.
package plain

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"atoom.id/common/cleantext"
	"atoom.id/transcribe"
	transcribev1alpha1 "atoom.id/transcribe/gen/atoom/transcribe/v1alpha1"
	"atoom.id/transcribe/gen/atoom/transcribe/v1alpha1/transcribev1alpha1connect"
)

// mediaType is conformance.PlainMediaType; the driver does not import the kit.
const mediaType = "audio/x-atoom-plain"

const (
	engineName    = "plain"
	engineVersion = "1"
	build         = "plain/1"
	// language is what the driver says of a recording with speech.
	language = "en"
)

// DefaultLimits are the limits of a driver whose host sets none. The time limit is short, so that the kit can pass it.
func DefaultLimits() *transcribev1alpha1.Limits {
	return &transcribev1alpha1.Limits{InputBytes: 25 << 20, DurationMs: 30_000, TextBytes: 256 << 10, Concurrency: 2}
}

// Driver is the test driver.
type Driver struct {
	transcribev1alpha1connect.UnimplementedTranscribeServiceHandler
	limits *transcribev1alpha1.Limits
	data   *transcribev1alpha1.DataFlow
	gate   *transcribe.Gate
}

var _ transcribev1alpha1connect.TranscribeServiceHandler = (*Driver)(nil)

// New makes a driver under limits.
func New(limits *transcribev1alpha1.Limits) (*Driver, error) {
	return NewClaiming(limits, transcribev1alpha1.Reach_REACH_MACHINE)
}

// NewClaiming makes a driver that says it sends the recording as far as reach. It sends it nowhere: it is for the kit's and a
// host's tests of the reach.
func NewClaiming(limits *transcribev1alpha1.Limits, reach transcribev1alpha1.Reach) (*Driver, error) {
	data := &transcribev1alpha1.DataFlow{Reach: reach}
	gate, err := transcribe.NewGate([]string{mediaType}, limits, transcribe.WithData(data))
	if err != nil {
		return nil, err
	}
	return &Driver{limits: proto.CloneOf(limits), data: data, gate: gate}, nil
}

// Handler returns the path and the handler of the service, for a server or socket.InProcess.
func (d *Driver) Handler() (string, http.Handler) {
	return transcribe.NewHandler(d, transcribe.Upload{})
}

// Capabilities says what the driver takes.
func (d *Driver) Capabilities(context.Context, *connect.Request[transcribev1alpha1.CapabilitiesRequest]) (*connect.Response[transcribev1alpha1.CapabilitiesResponse], error) {
	return connect.NewResponse(&transcribev1alpha1.CapabilitiesResponse{
		MediaTypes: []string{mediaType},
		Engine:     engine(),
		Limits:     proto.CloneOf(d.limits),
		Build:      build,
		Data:       proto.CloneOf(d.data),
	}), nil
}

// Transcribe takes one recording.
func (d *Driver) Transcribe(ctx context.Context, stream *connect.ClientStream[transcribev1alpha1.TranscribeRequest]) (*connect.Response[transcribev1alpha1.TranscribeResponse], error) {
	res, err := d.Serve(ctx, stream)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(res), nil
}

// Serve is Transcribe over any stream: the kit's own tests put faults between the two.
func (d *Driver) Serve(ctx context.Context, stream transcribe.Stream) (*transcribev1alpha1.TranscribeResponse, error) {
	return d.gate.Do(ctx, stream, func(*transcribev1alpha1.Source) (transcribe.Job, error) {
		return &job{limits: d.limits}, nil
	})
}

func engine() *transcribev1alpha1.Engine {
	return &transcribev1alpha1.Engine{Name: engineName, Version: engineVersion, Model: "plain-1", Service: "local"}
}

type job struct {
	bytes.Buffer
	limits *transcribev1alpha1.Limits
}

// Close drops the recording.
func (j *job) Close() error {
	j.Buffer = bytes.Buffer{}
	return nil
}

// Transcribe parses the recording.
func (j *job) Transcribe(ctx context.Context) (*transcribev1alpha1.TranscribeResponse, error) {
	stretches, err := parse(ctx, j.String())
	if err != nil {
		return nil, err
	}
	total := uint64(len(stretches)) * 1000
	limit := j.limits.GetDurationMs()
	extent := &transcribev1alpha1.Extent{TotalMs: total, ReadMs: total}
	if limit > 0 && total > limit {
		extent.ReadMs, extent.InputCut = limit, true
	}
	var segments []*transcribev1alpha1.Segment
	for i, lines := range stretches {
		start := uint64(i) * 1000
		if limit > 0 && start >= limit {
			break
		}
		segments = append(segments, &transcribev1alpha1.Segment{
			Text: cleantext.Clean(strings.Join(lines, "\n")), Time: &transcribev1alpha1.TimeSpan{StartMs: start, EndMs: start + 1000},
		})
	}
	segments, extent.TextCut = transcribe.Cut(segments, j.limits.GetTextBytes())
	// Every stretch of the format has its words, so this engine reports that nothing was lost.
	extent.Unread = &transcribev1alpha1.UnreadSpeech{}
	res := &transcribev1alpha1.TranscribeResponse{Segments: segments, Extent: extent, Engine: engine(), Build: build}
	if len(segments) > 0 {
		res.Language = language
	}
	return res, nil
}

// parse returns the lines of every stretch of speech.
func parse(ctx context.Context, file string) (stretches [][]string, err error) {
	rest, ok := strings.CutPrefix(file, "plain1\n")
	if !ok {
		return nil, transcribe.Refuse(transcribe.ReasonKind)
	}
	var lines []string
	for n := 0; ; n++ {
		if n%1024 == 0 && ctx.Err() != nil {
			return nil, errors.New("plain: the call is gone")
		}
		line, after, ok := strings.Cut(rest, "\n")
		rest = after
		text, isText := strings.CutPrefix(line, "say ")
		switch {
		case !ok:
			return nil, transcribe.Refuse(transcribe.ReasonBroken)
		case line == "end" && rest == "" && len(lines) == 0:
			return stretches, nil
		case line == "stop" && len(lines) > 0:
			stretches, lines = append(stretches, lines), nil
		case isText:
			lines = append(lines, text)
		default:
			return nil, transcribe.Refuse(transcribe.ReasonBroken)
		}
	}
}
