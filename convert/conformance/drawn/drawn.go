// Package drawn is a driver of the convert port with Draw, for TESTS ONLY, as package plain is without it. Its format
// (conformance.Drawn) is that of plain with the first line "drawn1", and a page line may name what the page looks like. Nothing is
// parsed but words: the driver paints the pictures itself. It exists so that the kit's cases of Draw are themselves tested, and to
// give a host's tests of the loop (mark, draw, read) a driver with no dependency. Do not use it for a file that matters.
package drawn

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"strings"
	"unicode"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"atoom.id/convert"
	"atoom.id/convert/conformance/plain"
	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
	"atoom.id/convert/gen/atoom/convert/v1alpha1/convertv1alpha1connect"
)

// mediaType is conformance.DrawnMediaType; the driver does not import the kit.
const mediaType = "text/x-atoom-drawn"

const (
	engineName    = "drawn"
	engineVersion = "1"
	build         = "drawn/1"
)

// The side of a picture when the request names none.
const defaultSide = 256

// The width of a page for a height of pageHeight, about that of A4.
const (
	pageWidth  = 200
	pageHeight = 283
)

// covers is how much of a page its pictures cover, in hundredths, for every kind of page there is.
var covers = map[string]int{
	"": 0, "lines": 0, "logo": 9,
	"scan": 100, "rotated": 100, "stamped": 100, "transparent": 100, "white": 100, "junk": 100, "huge": 100, "bomb": 100,
}

// The rules of the marks (record 0075).
const (
	coverMarked  = 25
	coverText    = 75
	enoughOfText = 32
)

// DefaultDrawing are the settings of Draw, small ones: tests draw many pages.
func DefaultDrawing() *convertv1alpha1.Drawing {
	return &convertv1alpha1.Drawing{
		MediaTypes: []string{convert.PictureType}, MaxSide: 1024, Pages: 4, Bytes: 4 << 20, WallMs: 60_000,
	}
}

// Driver is the test driver.
type Driver struct {
	convertv1alpha1connect.UnimplementedConvertServiceHandler
	limits  *convertv1alpha1.Limits
	drawing *convertv1alpha1.Drawing
	data    *convertv1alpha1.DataFlow
	gate    *convert.Gate
}

var _ convertv1alpha1connect.ConvertServiceHandler = (*Driver)(nil)

// New makes a driver under limits, with these settings of Draw.
func New(limits *convertv1alpha1.Limits, drawing *convertv1alpha1.Drawing) (*Driver, error) {
	return NewClaiming(limits, drawing, convertv1alpha1.Reach_REACH_MACHINE)
}

// NewClaiming makes a driver that says it sends the file as far as reach. It sends it nowhere: it is for the kit's and a host's
// tests of the reach.
func NewClaiming(limits *convertv1alpha1.Limits, drawing *convertv1alpha1.Drawing, reach convertv1alpha1.Reach) (*Driver, error) {
	data := &convertv1alpha1.DataFlow{Reach: reach}
	gate, err := convert.NewGate([]string{mediaType}, limits, convert.WithData(data), convert.WithDrawing(drawing))
	if err != nil {
		return nil, err
	}
	return &Driver{limits: proto.CloneOf(limits), drawing: proto.CloneOf(drawing), data: data, gate: gate}, nil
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
		Drawing:    proto.CloneOf(d.drawing),
	}), nil
}

// Convert takes one file.
func (d *Driver) Convert(ctx context.Context, stream *connect.ClientStream[convertv1alpha1.ConvertRequest]) (*connect.Response[convertv1alpha1.ConvertResponse], error) {
	res, err := d.ServeConvert(ctx, stream)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(res), nil
}

// ServeConvert is Convert over any stream: the kit's own tests put faults between the two.
func (d *Driver) ServeConvert(ctx context.Context, stream convert.Stream) (*convertv1alpha1.ConvertResponse, error) {
	return d.gate.Do(ctx, stream, func(src *convertv1alpha1.Source) (convert.Job, error) {
		return &convertJob{d: d, first: max(src.GetFirstPage(), 1)}, nil
	})
}

// Draw takes one file and draws pages of it.
func (d *Driver) Draw(ctx context.Context, stream *connect.ClientStream[convertv1alpha1.DrawRequest]) (*connect.Response[convertv1alpha1.DrawResponse], error) {
	res, err := d.ServeDraw(ctx, stream)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(res), nil
}

// ServeDraw is Draw over any stream.
func (d *Driver) ServeDraw(ctx context.Context, stream convert.DrawStream) (*convertv1alpha1.DrawResponse, error) {
	return d.gate.Draw(ctx, stream, func(asked *convertv1alpha1.DrawSource) (convert.DrawJob, error) {
		return &drawJob{d: d, asked: asked}, nil
	})
}

func engine() *convertv1alpha1.Engine {
	return &convertv1alpha1.Engine{Name: engineName, Version: engineVersion, Service: "local"}
}

// file holds the bytes of a job.
type file struct{ bytes.Buffer }

// Close drops the file.
func (f *file) Close() error {
	f.Buffer = bytes.Buffer{}
	return nil
}

func (f *file) parse(ctx context.Context) ([]plain.Page, error) {
	return plain.Parse(ctx, f.String(), "drawn1", func(kind string) bool {
		_, known := covers[kind]
		return known
	})
}

type convertJob struct {
	file
	d     *Driver
	first uint32
}

// Convert reads the text of the pages from the first one asked, and marks those that are pictures.
func (j *convertJob) Convert(ctx context.Context) (*convertv1alpha1.ConvertResponse, error) {
	pages, err := j.parse(ctx)
	if err != nil {
		return nil, err
	}
	total := uint32(len(pages)) //nolint:gosec // at most the lines of the input
	if j.first > 1 && j.first > total {
		return nil, convert.RefuseFirstPage()
	}
	extent := &convertv1alpha1.Extent{PagesTotal: total, FirstPage: j.first}
	pages = pages[min(j.first, total+1)-1:]
	if limit := int(j.d.limits.GetPages()); limit > 0 && len(pages) > limit {
		pages, extent.InputCut = pages[:limit], true
	}
	extent.PagesRead = uint32(len(pages)) //nolint:gosec // as above
	var pieces []*convertv1alpha1.Piece
	var picture, pictureText []uint32
	for i, p := range pages {
		number := j.first + uint32(i)
		text := convert.Clean(strings.Join(p.Lines, "\n"))
		pieces = append(pieces, &convertv1alpha1.Piece{Text: text, Place: &convertv1alpha1.Piece_Page{Page: number}})
		switch cover, few := covers[p.Kind], few(text); {
		case cover >= coverMarked && few:
			picture = append(picture, number)
		case cover >= coverText && !few:
			pictureText = append(pictureText, number)
		}
	}
	pieces, extent.TextCut = convert.Cut(pieces, j.d.limits.GetTextBytes())
	picture, pictureText, extent.MarksCut = convert.CutMarks(picture, pictureText)
	return &convertv1alpha1.ConvertResponse{
		Pieces: pieces, Extent: extent, Engine: engine(), Build: build,
		PicturePages: picture, PictureTextPages: pictureText,
	}, nil
}

// few reports whether text has too few characters to be the text of a page.
func few(text string) bool {
	n := 0
	for _, c := range text {
		if !unicode.IsSpace(c) {
			if n++; n >= enoughOfText {
				return false
			}
		}
	}
	return true
}

type drawJob struct {
	file
	d     *Driver
	asked *convertv1alpha1.DrawSource
}

// Draw paints the pages asked, until the answer holds as much as it may.
func (j *drawJob) Draw(ctx context.Context) (*convertv1alpha1.DrawResponse, error) {
	pages, err := j.parse(ctx)
	if err != nil {
		return nil, err
	}
	for _, n := range j.asked.GetPages() {
		if int(n) > len(pages) {
			return nil, convert.RefusePages()
		}
	}
	side := int(j.asked.GetMaxSide())
	if side == 0 {
		side = int(min(defaultSide, j.d.drawing.GetMaxSide()))
	}
	res := &convertv1alpha1.DrawResponse{Engine: engine(), Build: build}
	var size uint64
	for i, n := range j.asked.GetPages() {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		p := pages[n-1]
		switch p.Kind {
		case "junk":
			res.FailedPages = append(res.FailedPages, &convertv1alpha1.FailedPage{Page: n, Reason: convert.FailedPicture})
			continue
		case "bomb":
			if i == 0 {
				return nil, convert.Refuse(convert.ReasonBound)
			}
			return res, nil
		}
		img := paint(p, side)
		if oneColour(img) {
			res.BlankPages = append(res.BlankPages, n)
			continue
		}
		var out bytes.Buffer
		if err := png.Encode(&out, img); err != nil {
			return nil, err
		}
		if size += uint64(out.Len()); size > j.d.drawing.GetBytes() { //nolint:gosec // a length
			if i == 0 {
				return nil, convert.Refuse(convert.ReasonBound)
			}
			return res, nil
		}
		b := img.Bounds()
		res.Pictures = append(res.Pictures, &convertv1alpha1.PagePicture{
			Page: n, MediaType: convert.PictureType, Data: out.Bytes(),
			Width: uint32(b.Dx()), Height: uint32(b.Dy()), //nolint:gosec // at most the side
		})
	}
	return res, nil
}

// paint draws one page with its longer side at side: upright, grey on white.
func paint(p plain.Page, side int) *image.Gray {
	img := image.NewGray(image.Rect(0, 0, max(side*pageWidth/pageHeight, 1), side))
	w, h := img.Rect.Dx(), img.Rect.Dy()
	fill := func(x0, y0, x1, y1 int, c uint8) {
		for y := h * y0 / 100; y < max(h*y1/100, h*y0/100+1); y++ {
			for x := w * x0 / 100; x < max(w*x1/100, w*x0/100+1); x++ {
				img.SetGray(x, y, color.Gray{Y: c})
			}
		}
	}
	fill(0, 0, 100, 100, 255)
	switch p.Kind {
	case "scan", "rotated", "transparent", "huge":
		fill(5, 5, 25, 25, 0)
	case "stamped":
		fill(5, 5, 25, 25, 0)
		fill(75, 75, 95, 95, 0)
	case "lines":
		fill(5, 50, 95, 51, 0)
	case "logo":
		fill(5, 5, 30, 30, 64)
	case "": // the text, as a dark line
		if len(p.Lines) > 0 {
			fill(10, 10, 80, 12, 0)
		}
	}
	return img
}

func oneColour(img *image.Gray) bool {
	for _, v := range img.Pix {
		if v != img.Pix[0] {
			return false
		}
	}
	return true
}
