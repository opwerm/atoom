// Package plain is a driver of the convert port for TESTS ONLY. It reads a text format that was invented for the conformance kit
// (conformance.Plain), in memory, with no isolation and no engine. Do not use it for a file that matters: it exists to run every case
// of the kit, to show how a driver uses the gate, and to give a host's tests a driver with no dependency.
//
// The format is lines ending in a line feed: "plain1", then an optional "locked" (the file needs a password), then any number of
// pages, each a line "page" followed by lines "text WORDS", then "end" as the last line.
package plain

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"atoom.id/convert"
	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
	"atoom.id/convert/gen/atoom/convert/v1alpha1/convertv1alpha1connect"
)

// mediaType is conformance.PlainMediaType; the driver does not import the kit.
const mediaType = "text/x-atoom-plain"

const (
	engineName    = "plain"
	engineVersion = "1"
	build         = "plain/1"
)

// DefaultLimits are the limits of the record's mail column that apply to this driver.
func DefaultLimits() *convertv1alpha1.Limits {
	return &convertv1alpha1.Limits{InputBytes: 25 << 20, Pages: 30, TextBytes: 256 << 10, Concurrency: 2}
}

// Driver is the test driver.
type Driver struct {
	convertv1alpha1connect.UnimplementedConvertServiceHandler
	limits *convertv1alpha1.Limits
	data   *convertv1alpha1.DataFlow
	gate   *convert.Gate
}

var _ convertv1alpha1connect.ConvertServiceHandler = (*Driver)(nil)

// New makes a driver under limits.
func New(limits *convertv1alpha1.Limits) (*Driver, error) {
	return NewClaiming(limits, convertv1alpha1.Reach_REACH_MACHINE)
}

// NewClaiming makes a driver that says it sends the file as far as reach. It sends it nowhere: it is for the kit's and a host's
// tests of the reach.
func NewClaiming(limits *convertv1alpha1.Limits, reach convertv1alpha1.Reach) (*Driver, error) {
	data := &convertv1alpha1.DataFlow{Reach: reach}
	gate, err := convert.NewGate([]string{mediaType}, limits, convert.WithData(data))
	if err != nil {
		return nil, err
	}
	return &Driver{limits: proto.CloneOf(limits), data: data, gate: gate}, nil
}

// Handler returns the path and the handler of the service, for a server or socket.InProcess.
func (d *Driver) Handler() (string, http.Handler) {
	return convert.NewHandler(d, convert.Upload{})
}

// Capabilities says what the driver takes.
func (d *Driver) Capabilities(context.Context, *connect.Request[convertv1alpha1.CapabilitiesRequest]) (*connect.Response[convertv1alpha1.CapabilitiesResponse], error) {
	return connect.NewResponse(&convertv1alpha1.CapabilitiesResponse{
		MediaTypes: []string{mediaType},
		Engine:     engine(),
		Limits:     proto.CloneOf(d.limits),
		Build:      build,
		Data:       proto.CloneOf(d.data),
	}), nil
}

// Convert takes one file.
func (d *Driver) Convert(ctx context.Context, stream *connect.ClientStream[convertv1alpha1.ConvertRequest]) (*connect.Response[convertv1alpha1.ConvertResponse], error) {
	res, err := d.Serve(ctx, stream)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(res), nil
}

// Serve is Convert over any stream: the kit's own tests put faults between the two.
func (d *Driver) Serve(ctx context.Context, stream convert.Stream) (*convertv1alpha1.ConvertResponse, error) {
	return d.gate.Do(ctx, stream, func(*convertv1alpha1.Source) (convert.Job, error) {
		return &job{limits: d.limits}, nil
	})
}

func engine() *convertv1alpha1.Engine {
	return &convertv1alpha1.Engine{Name: engineName, Version: engineVersion, Service: "local"}
}

type job struct {
	bytes.Buffer
	limits *convertv1alpha1.Limits
}

// Close drops the file.
func (j *job) Close() error {
	j.Buffer = bytes.Buffer{}
	return nil
}

// Convert parses the file.
func (j *job) Convert(ctx context.Context) (*convertv1alpha1.ConvertResponse, error) {
	parsed, err := Parse(ctx, j.String(), "plain1", func(kind string) bool { return kind == "" })
	if err != nil {
		return nil, err
	}
	pages := make([][]string, len(parsed))
	for i, p := range parsed {
		pages[i] = p.Lines
	}
	extent := &convertv1alpha1.Extent{PagesTotal: uint32(len(pages))} //nolint:gosec // at most the lines of the input
	if limit := int(j.limits.GetPages()); limit > 0 && len(pages) > limit {
		pages, extent.InputCut = pages[:limit], true
	}
	extent.PagesRead = uint32(len(pages)) //nolint:gosec // as above
	var pieces []*convertv1alpha1.Piece
	for i, lines := range pages {
		text := convert.Clean(strings.Join(lines, "\n"))
		pieces = append(pieces, &convertv1alpha1.Piece{Text: text, Place: &convertv1alpha1.Piece_Page{Page: uint32(i + 1)}})
	}
	pieces, extent.TextCut = convert.Cut(pieces, j.limits.GetTextBytes())
	return &convertv1alpha1.ConvertResponse{Pieces: pieces, Extent: extent, Engine: engine(), Build: build}, nil
}

// Page is one page of a parsed file: the word after "page", if any, and its lines of text.
type Page struct {
	Kind  string
	Lines []string
}

// Parse reads the format under the first line magic, for this driver and for the one that draws (package drawn): a page line may
// name a kind, which kinds must know. A refusal it returns is one of the port's.
func Parse(ctx context.Context, file, magic string, kinds func(string) bool) (pages []Page, err error) {
	rest, ok := strings.CutPrefix(file, magic+"\n")
	if !ok {
		return nil, convert.Refuse(convert.ReasonKind)
	}
	if strings.HasPrefix(rest, "locked\n") {
		return nil, convert.Refuse(convert.ReasonEncrypted)
	}
	for n := 0; ; n++ {
		if n%1024 == 0 && ctx.Err() != nil {
			return nil, errors.New("plain: the call is gone")
		}
		line, after, ok := strings.Cut(rest, "\n")
		rest = after
		text, isText := strings.CutPrefix(line, "text ")
		kind, isPage := strings.CutPrefix(line, "page ")
		switch {
		case !ok:
			return nil, convert.Refuse(convert.ReasonBroken)
		case line == "end" && rest == "":
			return pages, nil
		case (line == "page" && kinds("")) || (isPage && kind != "" && kinds(kind)):
			if line == "page" {
				kind = ""
			}
			pages = append(pages, Page{Kind: kind})
		case isText && len(pages) > 0:
			pages[len(pages)-1].Lines = append(pages[len(pages)-1].Lines, text)
		default:
			return nil, convert.Refuse(convert.ReasonBroken)
		}
	}
}
