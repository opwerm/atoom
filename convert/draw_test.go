package convert_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"

	"atoom.id/common/codec"
	"atoom.id/common/refusal"
	"atoom.id/convert"
	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
	"atoom.id/convert/gen/atoom/convert/v1alpha1/convertv1alpha1connect"
)

// painter is a driver of Draw whose picture of every page is the file it was sent, for the tests of the gate and of SendDraw.
type painter struct {
	convertv1alpha1connect.UnimplementedConvertServiceHandler
	gate *convert.Gate
	fail error // what Draw returns, when set
	// answered, when set, are the pages the answer is of, instead of those asked.
	answered []uint32

	opened, closed atomic.Int32
}

type paintJob struct {
	bytes.Buffer
	p     *painter
	asked *convertv1alpha1.DrawSource
}

func (j *paintJob) Draw(context.Context) (*convertv1alpha1.DrawResponse, error) {
	if j.p.fail != nil {
		return nil, j.p.fail
	}
	res := &convertv1alpha1.DrawResponse{}
	pages := j.asked.GetPages()
	if j.p.answered != nil {
		pages = j.p.answered
	}
	for _, n := range pages {
		res.Pictures = append(res.Pictures, &convertv1alpha1.PagePicture{Page: n, MediaType: convert.PictureType, Data: j.Bytes()})
	}
	return res, nil
}

func (j *paintJob) Close() error { j.p.closed.Add(1); return nil }

func (p *painter) Draw(ctx context.Context, s *connect.ClientStream[convertv1alpha1.DrawRequest]) (*connect.Response[convertv1alpha1.DrawResponse], error) {
	res, err := p.gate.Draw(ctx, s, func(asked *convertv1alpha1.DrawSource) (convert.DrawJob, error) {
		p.opened.Add(1)
		return &paintJob{p: p, asked: asked}, nil
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(res), nil
}

func settings() *convertv1alpha1.Drawing {
	return &convertv1alpha1.Drawing{MediaTypes: []string{convert.PictureType}, MaxSide: 100, Pages: 3, Bytes: 1 << 20, WallMs: 1000}
}

func servePainter(t *testing.T, opts ...convert.GateOption) (*painter, convertv1alpha1connect.ConvertServiceClient) {
	t.Helper()
	gate, err := convert.NewGate([]string{"text/x-echo"}, &convertv1alpha1.Limits{InputBytes: 8 << 20, TextBytes: 1 << 20, Concurrency: 1}, opts...)
	if err != nil {
		t.Fatal(err)
	}
	p := &painter{gate: gate}
	mux := http.NewServeMux()
	// NewHandler, so the upload of Draw goes through the bounds as that of Convert does.
	mux.Handle(convert.NewHandler(p, convert.Upload{}, codec.HandlerOptions()...))
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return p, convertv1alpha1connect.NewConvertServiceClient(s.Client(), s.URL)
}

func ask(size int, pages ...uint32) *convertv1alpha1.DrawSource {
	return &convertv1alpha1.DrawSource{Source: source(size), Pages: pages}
}

func fieldOf(t *testing.T, err error) string {
	t.Helper()
	field, ok := refusal.FieldPath(err)
	if !ok {
		t.Fatalf("%v: no Refusal detail", err)
	}
	return field
}

func TestSendDrawSendsTheWholeFileAndTakesThePages(t *testing.T) {
	p, c := servePainter(t, convert.WithDrawing(settings()))
	file := strings.Repeat("y", 2*convert.ChunkBytes+3)
	// The pictures echo the file: two of them pass the default read limit of no Go client.
	res, err := convert.SendDraw(t.Context(), c, ask(len(file), 2, 5), strings.NewReader(file))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.GetPictures()) != 2 || res.GetPictures()[0].GetPage() != 2 || string(res.GetPictures()[1].GetData()) != file {
		t.Fatalf("the answer holds %d pictures", len(res.GetPictures()))
	}
	if p.opened.Load() != 1 || p.closed.Load() != 1 {
		t.Errorf("%d jobs opened, %d closed", p.opened.Load(), p.closed.Load())
	}
	_, err = convert.SendDraw(t.Context(), c, ask(10, 1), strings.NewReader("123"))
	var re *convert.ReadError
	if !errors.As(err, &re) || !errors.Is(err, convert.ErrSize) {
		t.Errorf("a short file: %v", err)
	}
}

// An answer that is not of the first pages asked, each once, is not taken.
func TestSendDrawTakesTheFirstPagesAskedAlone(t *testing.T) {
	p, c := servePainter(t, convert.WithDrawing(settings()))
	for name, tc := range map[string]struct {
		answered []uint32
		taken    bool
	}{
		"none":         {[]uint32{}, false},
		"the first":    {[]uint32{2}, true},
		"all":          {[]uint32{2, 5}, true},
		"the second":   {[]uint32{5}, false},
		"another":      {[]uint32{3}, false},
		"one twice":    {[]uint32{2, 2}, false},
		"one too many": {[]uint32{2, 5, 7}, false},
	} {
		p.answered = tc.answered
		res, err := convert.SendDraw(t.Context(), c, ask(3, 2, 5), strings.NewReader("abc"))
		if tc.taken != (err == nil) || !tc.taken && (!errors.Is(err, convert.ErrDrawnPages) || res != nil) {
			t.Errorf("%s: %v %v", name, res, err)
		}
	}
}

func TestTheGateHoldsARequestOfDraw(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*convertv1alpha1.DrawSource)
		reason string
		field  string
	}{
		"no page":              {func(d *convertv1alpha1.DrawSource) { d.Pages = nil }, convert.ReasonSchema, "source.pages"},
		"page 0":               {func(d *convertv1alpha1.DrawSource) { d.Pages = []uint32{0} }, convert.ReasonSchema, "source.pages"},
		"a page twice":         {func(d *convertv1alpha1.DrawSource) { d.Pages = []uint32{2, 2} }, convert.ReasonSchema, "source.pages"},
		"descending":           {func(d *convertv1alpha1.DrawSource) { d.Pages = []uint32{2, 1} }, convert.ReasonSchema, "source.pages"},
		"more than the driver": {func(d *convertv1alpha1.DrawSource) { d.Pages = []uint32{1, 2, 3, 4} }, convert.ReasonSchema, "source.pages"},
		"a side too long":      {func(d *convertv1alpha1.DrawSource) { d.MaxSide = 101 }, convert.ReasonSchema, "source.max_side"},
		"first_page":           {func(d *convertv1alpha1.DrawSource) { d.Source.FirstPage = 1 }, convert.ReasonSchema, "source.source.first_page"},
		"no source":            {func(d *convertv1alpha1.DrawSource) { d.Source = nil }, convert.ReasonSchema, "source"},
		"no media type":        {func(d *convertv1alpha1.DrawSource) { d.Source.MediaType = "" }, convert.ReasonSchema, "source.source.media_type"},
		"another kind":         {func(d *convertv1alpha1.DrawSource) { d.Source.MediaType = "a/b" }, convert.ReasonKind, "source.source.media_type"},
		"empty":                {func(d *convertv1alpha1.DrawSource) { d.Source.Size = 0 }, convert.ReasonKind, "source.source.size"},
		"over the input bound": {func(d *convertv1alpha1.DrawSource) { d.Source.Size = 9 << 20 }, convert.ReasonBound, "source.source.size"},
	} {
		t.Run(name, func(t *testing.T) {
			p, c := servePainter(t, convert.WithDrawing(settings()))
			d := ask(2, 1)
			tc.change(d)
			// The request as it is, without the checks SendDraw makes of its reader.
			stream := c.Draw(t.Context())
			_ = stream.Send(&convertv1alpha1.DrawRequest{Content: &convertv1alpha1.DrawRequest_Source{Source: d}})
			_ = stream.Send(&convertv1alpha1.DrawRequest{Content: &convertv1alpha1.DrawRequest_Chunk{Chunk: []byte("ok")}})
			_, err := stream.CloseAndReceive()
			if _, reason := convert.Classify(err); reason != tc.reason {
				t.Fatalf("%v; want %s", err, tc.reason)
			}
			if got := fieldOf(t, err); got != tc.field {
				t.Errorf("field %q, want %q", got, tc.field)
			}
			if p.opened.Load() != 0 {
				t.Error("a job was opened for a refused request")
			}
		})
	}
}

func TestDrawKeepsAJobsRefusalOfAPage(t *testing.T) {
	p, c := servePainter(t, convert.WithDrawing(settings()))
	p.fail = convert.RefusePages()
	_, err := convert.SendDraw(t.Context(), c, ask(2, 7), strings.NewReader("ok"))
	if _, reason := convert.Classify(err); reason != convert.ReasonSchema || fieldOf(t, err) != "source.pages" {
		t.Fatalf("a page beyond the file: %v", err)
	}
	p.fail = convert.RefuseFirstPage()
	_, err = convert.SendDraw(t.Context(), c, ask(2, 1), strings.NewReader("ok"))
	if fieldOf(t, err) != "source.first_page" {
		t.Errorf("a first_page beyond the file: %v", err)
	}
}

// A driver that sends a file further than the source allows refuses before the bytes, for Draw as for Convert.
func TestDrawHoldsTheReach(t *testing.T) {
	data := &convertv1alpha1.DataFlow{Reach: convertv1alpha1.Reach_REACH_NETWORK}
	for name, tc := range map[string]struct {
		allowed convertv1alpha1.Reach
		refused bool
	}{
		"no reach": {0, true},
		"narrower": {convertv1alpha1.Reach_REACH_MACHINE, true},
		"as far":   {convertv1alpha1.Reach_REACH_NETWORK, false},
	} {
		p, c := servePainter(t, convert.WithData(data), convert.WithDrawing(settings()))
		d := ask(2, 1)
		d.Source.AllowedReach = tc.allowed
		_, err := convert.SendDraw(t.Context(), c, d, strings.NewReader("ok"))
		if !tc.refused {
			if err != nil {
				t.Errorf("%s: %v", name, err)
			}
			continue
		}
		if _, reason := convert.Classify(err); reason != convert.ReasonReach || fieldOf(t, err) != "source.source.allowed_reach" {
			t.Errorf("%s: %v", name, err)
		}
		if p.opened.Load() != 0 {
			t.Errorf("%s: a job was opened", name)
		}
	}
}

// Send gives no answer of a driver that ignored a first_page above 1: the echo driver knows no such field.
func TestSendTakesNoAnswerOfADriverThatIgnoredFirstPage(t *testing.T) {
	_, c := serve(t, 100)
	for first, want := range map[uint32]error{0: nil, 1: nil, 501: convert.ErrFirstPage} {
		src := source(2)
		src.FirstPage = first
		res, err := convert.Send(t.Context(), c, src, strings.NewReader("ok"))
		if !errors.Is(err, want) || (want != nil) != (res == nil) {
			t.Errorf("first_page %d: %v, %v", first, res, err)
		}
	}
}

func TestAGateWithoutDrawingDrawsNothing(t *testing.T) {
	p, c := servePainter(t)
	_, err := convert.SendDraw(t.Context(), c, ask(2, 1), strings.NewReader("ok"))
	if connect.CodeOf(err) != connect.CodeUnimplemented || p.opened.Load() != 0 {
		t.Fatalf("Draw of a driver that draws nothing: %v", err)
	}
}

func TestNewGateRefusesSettingsOfDrawing(t *testing.T) {
	limits := &convertv1alpha1.Limits{InputBytes: 1, TextBytes: 1, Concurrency: 1}
	for name, change := range map[string]func(*convertv1alpha1.Drawing){
		"no media type": func(d *convertv1alpha1.Drawing) { d.MediaTypes = nil },
		"no side":       func(d *convertv1alpha1.Drawing) { d.MaxSide = 0 },
		"side":          func(d *convertv1alpha1.Drawing) { d.MaxSide = convert.MaxDrawSide + 1 },
		"no pages":      func(d *convertv1alpha1.Drawing) { d.Pages = 0 },
		"pages":         func(d *convertv1alpha1.Drawing) { d.Pages = convert.MaxDrawPages + 1 },
		"no bytes":      func(d *convertv1alpha1.Drawing) { d.Bytes = 0 },
		"bytes":         func(d *convertv1alpha1.Drawing) { d.Bytes = convert.MaxDrawBytes + 1 },
		"no wall":       func(d *convertv1alpha1.Drawing) { d.WallMs = 0 },
	} {
		d := settings()
		change(d)
		if _, err := convert.NewGate([]string{"a/b"}, limits, convert.WithDrawing(d)); err == nil {
			t.Errorf("%s: not refused", name)
		}
	}
}

func TestRemainingAndCutMarks(t *testing.T) {
	res := &convertv1alpha1.DrawResponse{
		Pictures:    []*convertv1alpha1.PagePicture{{Page: 1}},
		BlankPages:  []uint32{3},
		FailedPages: []*convertv1alpha1.FailedPage{{Page: 4, Reason: convert.FailedPicture}},
	}
	if got := convert.Remaining([]uint32{1, 2, 3, 4, 5}, res); !slices.Equal(got, []uint32{2, 5}) {
		t.Errorf("Remaining = %v", got)
	}

	odd, even := make([]uint32, convert.MaxMarkedPages), make([]uint32, convert.MaxMarkedPages)
	for i := range odd {
		odd[i], even[i] = uint32(2*i+1), uint32(2*i+2)
	}
	a, b, cut := convert.CutMarks(odd, even)
	if !cut || len(a) != convert.MaxMarkedPages/2 || len(b) != convert.MaxMarkedPages/2 || b[len(b)-1] != convert.MaxMarkedPages {
		t.Errorf("CutMarks kept %d and %d, cut %v", len(a), len(b), cut)
	}
	a, b, cut = convert.CutMarks([]uint32{1}, []uint32{2})
	if cut || len(a) != 1 || len(b) != 1 {
		t.Errorf("CutMarks cut what fits")
	}
	if got := convert.DrawReadLimit(32 << 20); got != 64<<20+64<<10 {
		t.Errorf("DrawReadLimit = %d", got)
	}
}
