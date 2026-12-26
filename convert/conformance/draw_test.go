package conformance_test

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"slices"
	"testing"

	"connectrpc.com/connect"

	"atoom.id/common/refusal"
	"atoom.id/convert"
	"atoom.id/convert/conformance"
	"atoom.id/convert/conformance/drawn"
	"atoom.id/convert/conformance/plain"
	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
)

func drawnOptions() conformance.Options {
	o := options()
	o.Files = []conformance.Files{conformance.Drawn()}
	return o
}

// The test driver that draws holds to every case, also when an answer holds one page, or a few bytes.
func TestTheDrawnDriverPasses(t *testing.T) {
	large := plain.DefaultLimits()
	large.TextBytes, large.Pages, large.Concurrency = 6<<20, 100, 1
	for name, tc := range map[string]struct {
		limits  *convertv1alpha1.Limits
		change  func(*convertv1alpha1.Drawing)
		skipped []string
	}{
		"default": {plain.DefaultLimits(), func(*convertv1alpha1.Drawing) {},
			[]string{"a_large_answer_arrives_whole", "a_file_is_not_sent_further_than_allowed", "a_draw_is_not_sent_further_than_allowed"}},
		"large": {large, func(*convertv1alpha1.Drawing) {},
			[]string{"a_file_is_not_sent_further_than_allowed", "a_draw_is_not_sent_further_than_allowed"}},
		"one page an answer": {plain.DefaultLimits(), func(d *convertv1alpha1.Drawing) { d.Pages = 1 },
			[]string{"a_large_answer_arrives_whole", "a_file_is_not_sent_further_than_allowed", "a_draw_is_not_sent_further_than_allowed"}},
		// A picture of the kit's side is a few hundred bytes to a few KiB.
		"few bytes an answer": {plain.DefaultLimits(), func(d *convertv1alpha1.Drawing) { d.Bytes = 2 << 10 },
			[]string{"a_large_answer_arrives_whole", "a_file_is_not_sent_further_than_allowed", "a_draw_is_not_sent_further_than_allowed"}},
	} {
		t.Run(name, func(t *testing.T) {
			settings := drawn.DefaultDrawing()
			tc.change(settings)
			d, err := drawn.New(tc.limits, settings)
			if err != nil {
				t.Fatal(err)
			}
			path, h := d.Handler()
			c, stop := conformance.InProcess(path, h)
			defer stop()
			var names, skipped []string
			for _, r := range conformance.Run(t.Context(), c, drawnOptions()) {
				names = append(names, r.Name)
				if r.Skipped != "" {
					skipped = append(skipped, r.Name)
				}
				if r.Err != nil {
					t.Errorf("%s: %v", r.Name, r.Err)
				}
			}
			if want := slices.Concat(conformance.Cases(), conformance.DrawCases()); !slices.Equal(names, want) {
				t.Errorf("cases run: %q", names)
			}
			if !slices.Equal(skipped, tc.skipped) {
				t.Errorf("cases skipped: %q, want %q", skipped, tc.skipped)
			}
		})
	}
}

// A driver with drawing that leaves its machine passes when it holds the reach of Draw, and is caught when it does not.
func TestTheKitHoldsTheReachOfDraw(t *testing.T) {
	for name, tc := range map[string]struct {
		ignores bool
		want    []string
	}{
		"holds":   {false, nil},
		"ignores": {true, []string{"a_draw_is_not_sent_further_than_allowed"}},
	} {
		t.Run(name, func(t *testing.T) {
			d, err := drawn.NewClaiming(plain.DefaultLimits(), drawn.DefaultDrawing(), convertv1alpha1.Reach_REACH_NETWORK)
			if err != nil {
				t.Fatal(err)
			}
			p := painting{Driver: d}
			if tc.ignores {
				p.request = func(s *convertv1alpha1.DrawSource) {
					if s.GetSource() != nil {
						s.Source.AllowedReach = convertv1alpha1.Reach_REACH_HOSTED
					}
				}
			}
			path, h := convert.NewHandler(p, convert.Upload{})
			c, stop := conformance.InProcess(path, h)
			defer stop()
			var failed []string
			for _, r := range conformance.Run(t.Context(), c, drawnOptions()) {
				if r.Err != nil {
					t.Logf("%s: %v", r.Name, r.Err)
					failed = append(failed, r.Name)
				}
			}
			if !slices.Equal(failed, tc.want) {
				t.Errorf("failed cases %q, want %q", failed, tc.want)
			}
		})
	}
}

// More marked pages than the port's most: the answer holds the lowest 8,192 and says marks_cut.
func TestMoreMarksThanAnAnswerHolds(t *testing.T) {
	limits := plain.DefaultLimits()
	limits.Pages = 0
	d, err := drawn.New(limits, drawn.DefaultDrawing())
	if err != nil {
		t.Fatal(err)
	}
	path, h := d.Handler()
	c, stop := conformance.InProcess(path, h)
	defer stop()
	pages := make([]conformance.Page, convert.MaxMarkedPages+1)
	for i := range pages {
		pages[i] = conformance.Page{Kind: conformance.PageScan}
	}
	data, err := conformance.Drawn().Pages(pages)
	if err != nil || data == nil {
		t.Fatal("no file", err)
	}
	res, err := convert.Send(t.Context(), c, &convertv1alpha1.Source{Size: uint64(len(data)), MediaType: conformance.DrawnMediaType}, bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	marked := res.GetPicturePages()
	if !res.GetExtent().GetMarksCut() || len(marked) != convert.MaxMarkedPages || marked[len(marked)-1] != convert.MaxMarkedPages {
		t.Errorf("marks_cut %v, %d marks", res.GetExtent().GetMarksCut(), len(marked))
	}
}

// painting is a deliberately wrong driver with drawing: it changes what comes in or what goes out.
type painting struct {
	*drawn.Driver
	answer  func(*convertv1alpha1.ConvertResponse)
	source  func(*convertv1alpha1.Source)
	request func(*convertv1alpha1.DrawSource)
	drawing func(*convertv1alpha1.DrawResponse, error) (*convertv1alpha1.DrawResponse, error)
}

func (p painting) Convert(ctx context.Context, s *connect.ClientStream[convertv1alpha1.ConvertRequest]) (*connect.Response[convertv1alpha1.ConvertResponse], error) {
	var stream convert.Stream = s
	if p.source != nil {
		stream = retyped{s, p.source}
	}
	res, err := p.ServeConvert(ctx, stream)
	if err != nil {
		return nil, err
	}
	if p.answer != nil {
		p.answer(res)
	}
	return connect.NewResponse(res), nil
}

type askedOtherwise struct {
	convert.DrawStream
	change func(*convertv1alpha1.DrawSource)
}

func (s askedOtherwise) Receive() bool {
	ok := s.DrawStream.Receive()
	if src := s.Msg().GetSource(); ok && src != nil {
		s.change(src)
	}
	return ok
}

func (p painting) Draw(ctx context.Context, s *connect.ClientStream[convertv1alpha1.DrawRequest]) (*connect.Response[convertv1alpha1.DrawResponse], error) {
	var stream convert.DrawStream = s
	if p.request != nil {
		stream = askedOtherwise{s, p.request}
	}
	res, err := p.ServeDraw(ctx, stream)
	if p.drawing != nil {
		res, err = p.drawing(res, err)
	}
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(res), nil
}

// each changes every picture of an answer.
func each(change func(image.Image) image.Image) func(*convertv1alpha1.DrawResponse, error) (*convertv1alpha1.DrawResponse, error) {
	return func(res *convertv1alpha1.DrawResponse, err error) (*convertv1alpha1.DrawResponse, error) {
		for _, p := range res.GetPictures() {
			img, derr := png.Decode(bytes.NewReader(p.GetData()))
			if derr != nil {
				return nil, derr
			}
			img = change(img)
			var out bytes.Buffer
			if eerr := png.Encode(&out, img); eerr != nil {
				return nil, eerr
			}
			p.Data = out.Bytes()
			p.Width, p.Height = uint32(img.Bounds().Dx()), uint32(img.Bounds().Dy()) //nolint:gosec // small
		}
		return res, err
	}
}

// turned is a picture upside down.
func turned(in image.Image) image.Image {
	b := in.Bounds()
	out := image.NewGray(b)
	for y := range b.Dy() {
		for x := range b.Dx() {
			out.Set(b.Dx()-1-x, b.Dy()-1-y, in.At(x, y))
		}
	}
	return out
}

// halved is a picture at half its sides.
func halved(in image.Image) image.Image {
	b := in.Bounds()
	out := image.NewGray(image.Rect(0, 0, b.Dx()/2, b.Dy()/2))
	for y := range b.Dy() / 2 {
		for x := range b.Dx() / 2 {
			out.Set(x, y, in.At(2*x, 2*y))
		}
	}
	return out
}

// Every wrong driver with drawing fails in the case that is meant for its fault.
func TestAWrongDrawingDriverFailsInItsCase(t *testing.T) {
	for name, tc := range map[string]struct {
		wrong painting
		fails string // the case that must fail; others may fail with it
	}{
		"marks no page": {painting{answer: func(r *convertv1alpha1.ConvertResponse) { r.PicturePages = nil }},
			"pages_that_are_pictures_are_marked"},
		"ignores first_page": {painting{source: func(s *convertv1alpha1.Source) { s.FirstPage = 0 }},
			"a_long_file_is_converted_from_a_page"},
		"draws small": {painting{drawing: each(halved)}, "each_page_asked_is_drawn_once_in_order"},
		"not upright": {painting{drawing: each(turned)}, "a_page_is_drawn_as_a_viewer_shows_it"},
		"skips a page": {painting{drawing: func(r *convertv1alpha1.DrawResponse, err error) (*convertv1alpha1.DrawResponse, error) {
			if len(r.GetPictures()) > 1 {
				r.Pictures = slices.Delete(r.Pictures, 0, 1)
			}
			return r, err
		}}, "each_page_asked_is_drawn_once_in_order"},
		"sends a blank page": {painting{drawing: func(r *convertv1alpha1.DrawResponse, err error) (*convertv1alpha1.DrawResponse, error) {
			if r != nil {
				r.BlankPages = nil
			}
			return r, err
		}}, "a_blank_page_is_named_and_not_sent"},
		"calls a failed picture blank": {painting{drawing: func(r *convertv1alpha1.DrawResponse, err error) (*convertv1alpha1.DrawResponse, error) {
			for _, f := range r.GetFailedPages() {
				r.BlankPages = append(r.BlankPages, f.GetPage())
			}
			if r != nil {
				r.FailedPages = nil
			}
			return r, err
		}}, "a_picture_that_cannot_be_decoded_fails_its_page"},
		"takes a page twice": {painting{request: func(d *convertv1alpha1.DrawSource) {
			d.Pages = slices.Compact(d.Pages)
		}}, "a_draw_request_that_is_not_right"},
		"calls a page too large sick": {painting{drawing: func(r *convertv1alpha1.DrawResponse, err error) (*convertv1alpha1.DrawResponse, error) {
			if reason, _ := refusal.Reason(err); reason == convert.ReasonBound {
				err = convert.Refuse(convert.ReasonEngine)
			}
			return r, err
		}}, "a_picture_too_large_to_decode_ends_the_answer"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d, err := drawn.New(plain.DefaultLimits(), drawn.DefaultDrawing())
			if err != nil {
				t.Fatal(err)
			}
			w := tc.wrong
			w.Driver = d
			path, h := convert.NewHandler(w, convert.Upload{})
			c, stop := conformance.InProcess(path, h)
			defer stop()
			var failed []string
			for _, r := range conformance.Run(t.Context(), c, drawnOptions()) {
				if r.Err != nil {
					t.Logf("%s: %v", r.Name, r.Err)
					failed = append(failed, r.Name)
				}
			}
			if !slices.Contains(failed, tc.fails) {
				t.Errorf("failed cases %q, want %s among them", failed, tc.fails)
			}
		})
	}
}
