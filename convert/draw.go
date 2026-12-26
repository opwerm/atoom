package convert

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
	"atoom.id/convert/gen/atoom/convert/v1alpha1/convertv1alpha1connect"
)

// The bounds of the settings of Draw and of the marks of an answer (record 0075).
const (
	// MaxDrawSide is the longest side of a picture a driver may offer, in pixels.
	MaxDrawSide = 4096
	// MaxDrawPages is the most pages of one call a driver may offer.
	MaxDrawPages = 256
	// MaxDrawBytes is the most picture bytes of one answer a driver may offer.
	MaxDrawBytes = 128 << 20
	// MaxMarkedPages is the most page numbers the two lists of marks of an answer hold together.
	MaxMarkedPages = 8192
)

// PictureType is the media type of the pictures of Draw.
const PictureType = "image/png"

// The reasons of a FailedPage.
const (
	FailedPageLoad = "page"    // the engine cannot load the page
	FailedPicture  = "picture" // the engine cannot decode a picture of the page
)

// DrawJob is one call of Draw in a driver's hands, as a [Job] is one of Convert. Draw returns the answer or a refusal made with
// [Refuse] or [RefusePages], returned as it is.
type DrawJob interface {
	io.Writer
	Draw(ctx context.Context) (*convertv1alpha1.DrawResponse, error)
	Close() error
}

// DrawStream is the request stream of Draw, as a handler gets it (*connect.ClientStream[convertv1alpha1.DrawRequest]).
type DrawStream interface {
	Receive() bool
	Msg() *convertv1alpha1.DrawRequest
	Err() error
}

// WithDrawing says that the driver draws pages, under these settings. The driver names the same in Capabilities.
func WithDrawing(drawing *convertv1alpha1.Drawing) GateOption {
	return func(g *Gate) { g.drawing = proto.CloneOf(drawing) }
}

func checkDrawing(d *convertv1alpha1.Drawing) error {
	switch {
	case len(d.GetMediaTypes()) == 0:
		return errors.New("convert: drawing without a media type of its pictures")
	case d.GetMaxSide() == 0, d.GetMaxSide() > MaxDrawSide:
		return fmt.Errorf("convert: drawing.max_side %d is not 1 to %d", d.GetMaxSide(), MaxDrawSide)
	case d.GetPages() == 0, d.GetPages() > MaxDrawPages:
		return fmt.Errorf("convert: drawing.pages %d is not 1 to %d", d.GetPages(), MaxDrawPages)
	case d.GetBytes() == 0, d.GetBytes() > MaxDrawBytes:
		return fmt.Errorf("convert: drawing.bytes %d is not 1 to %d", d.GetBytes(), MaxDrawBytes)
	case d.GetWallMs() == 0:
		return errors.New("convert: drawing.wall_ms is not set")
	}
	return nil
}

// risingPages reports whether pages are numbers from 1, each above the one before.
func risingPages(pages []uint32) bool {
	var last uint32
	for _, p := range pages {
		if p <= last {
			return false
		}
		last = p
	}
	return true
}

// Draw serves one call of Draw, as [Gate.Do] serves one of Convert, and with the same places. It holds the request to the settings
// of [WithDrawing]: at least one page and at most their number, rising from 1, a side that is not too long, and no first_page
// (schema). That a page is beyond the file only the job can see; it says so with [RefusePages]. A gate with no settings of drawing
// answers unimplemented.
func (g *Gate) Draw(ctx context.Context, stream DrawStream, open func(*convertv1alpha1.DrawSource) (DrawJob, error)) (*convertv1alpha1.DrawResponse, error) {
	if g.drawing == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("convert: the driver draws no pages"))
	}
	if !stream.Receive() {
		return nil, streamEnd(ctx, stream, refuse(ReasonSchema, "source"))
	}
	first, ok := stream.Msg().GetContent().(*convertv1alpha1.DrawRequest_Source)
	if !ok || first.Source.GetSource() == nil {
		return nil, refuse(ReasonSchema, "source")
	}
	asked := proto.CloneOf(first.Source)
	pages := asked.GetPages()
	switch {
	case asked.GetSource().GetFirstPage() != 0:
		return nil, refuse(ReasonSchema, "source.source.first_page")
	case asked.GetMaxSide() > g.drawing.GetMaxSide():
		return nil, refuse(ReasonSchema, "source.max_side")
	case len(pages) == 0, len(pages) > int(g.drawing.GetPages()), !risingPages(pages):
		return nil, refuse(ReasonSchema, "source.pages")
	}
	chunk := func() ([]byte, bool) {
		c, ok := stream.Msg().GetContent().(*convertv1alpha1.DrawRequest_Chunk)
		if !ok {
			return nil, false
		}
		return c.Chunk, true
	}
	return receive(ctx, g, upload{stream, chunk, asked.GetSource(), "source.source."},
		func() (DrawJob, error) { return open(asked) }, DrawJob.Draw)
}

// SendDraw asks for the pictures of pages of one file, as [Send] converts it: ask.Source.Size bytes of r follow the request. The
// client's read limit must hold the answer ([DrawReadLimit]). An answer that is not of a first part of the pages asked, each once,
// is [ErrDrawnPages]: a host must not take the picture of one page for that of another.
func SendDraw(ctx context.Context, client convertv1alpha1connect.ConvertServiceClient, ask *convertv1alpha1.DrawSource, r io.Reader) (*convertv1alpha1.DrawResponse, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	res, err := send(ctx, cancel, client.Draw(ctx),
		&convertv1alpha1.DrawRequest{Content: &convertv1alpha1.DrawRequest_Source{Source: ask}},
		func(b []byte) *convertv1alpha1.DrawRequest {
			return &convertv1alpha1.DrawRequest{Content: &convertv1alpha1.DrawRequest_Chunk{Chunk: b}}
		}, ask.GetSource().GetSize(), r)
	if err == nil && !firstPart(ask.GetPages(), res) {
		return nil, ErrDrawnPages
	}
	return res, err
}

// ErrDrawnPages says that a driver answered Draw with pages that are not a first part of those asked.
var ErrDrawnPages = errors.New("convert: the answer of Draw is not of the first pages asked")

// firstPart reports whether the pictures, blank and failed pages of res are the first pages of asked, each once, and at least one:
// a host that asks for the rest until there is none would else never end.
func firstPart(asked []uint32, res *convertv1alpha1.DrawResponse) bool {
	n := len(res.GetPictures()) + len(res.GetBlankPages()) + len(res.GetFailedPages())
	return n > 0 && n <= len(asked) && slices.Equal(Remaining(asked, res), asked[n:])
}

// DrawReadLimit is the least read limit a client needs for the answers of Draw of a driver with these drawing.bytes: twice that,
// for the framing and a JSON codec, and 64 KiB more, and never below 4 MiB.
func DrawReadLimit(bytes uint64) int {
	return int(max(defaultReadBytes, 2*min(bytes, MaxDrawBytes)+answerBytes))
}

// Remaining are the pages of asked that an answer of Draw does not cover: what a host asks for next, in their order.
func Remaining(asked []uint32, res *convertv1alpha1.DrawResponse) []uint32 {
	done := map[uint32]bool{}
	for _, p := range res.GetPictures() {
		done[p.GetPage()] = true
	}
	for _, p := range res.GetBlankPages() {
		done[p] = true
	}
	for _, p := range res.GetFailedPages() {
		done[p.GetPage()] = true
	}
	return slices.DeleteFunc(slices.Clone(asked), func(p uint32) bool { return done[p] })
}

// CutMarks keeps at most [MaxMarkedPages] of the two lists of marks together, those of the lowest pages. Each list is rising. cut
// says that pages were left out, which a driver sets as Extent.marks_cut.
func CutMarks(picture, pictureText []uint32) (keptPicture, keptPictureText []uint32, cut bool) {
	if len(picture)+len(pictureText) <= MaxMarkedPages {
		return picture, pictureText, false
	}
	i, j := 0, 0
	for i+j < MaxMarkedPages {
		if i < len(picture) && (j >= len(pictureText) || picture[i] <= pictureText[j]) {
			i++
		} else {
			j++
		}
	}
	return picture[:i], pictureText[:j], true
}
