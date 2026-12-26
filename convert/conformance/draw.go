package conformance

import (
	"context"
	"image"
	"image/color"
	"image/png"
	"io"
	"slices"
	"strconv"
	"sync"
	"time"

	"connectrpc.com/connect"

	"atoom.id/convert"
	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
)

// The cases of Draw and of the marks of an answer (record 0075). They run for a driver whose Capabilities name drawing, after the
// cases of Convert.
var drawCases = []testCase{
	{"drawing_names_its_limits", drawingLimits},
	{"pages_that_are_pictures_are_marked", marks},
	{"each_page_asked_is_drawn_once_in_order", drawnInOrder},
	{"a_page_is_drawn_as_a_viewer_shows_it", asShown},
	{"a_blank_page_is_named_and_not_sent", blankPages},
	{"a_picture_that_cannot_be_decoded_fails_its_page", junkPicture},
	{"a_very_large_page_is_drawn_small", hugePage},
	{"a_picture_too_large_to_decode_ends_the_answer", bombPicture},
	{"a_draw_request_that_is_not_right", drawSchema},
	{"never_a_draw_of_a_bad_file", drawBadFiles},
	{"no_refusal_of_draw_holds_a_word_of_the_file", drawNoEcho},
	{"a_draw_is_not_sent_further_than_allowed", drawFurther},
	{"a_draw_cancelled_while_bytes_are_sent", drawCancelled},
	{"a_draw_cancelled_while_the_engine_draws", drawCancelledDrawing},
	{"a_stalled_draw_upload_frees_its_place", drawStalled},
	{"many_draws_at_once_answer_or_say_busy", manyDraws},
}

// DrawCases are the names of the cases that a driver with drawing is held to besides [Cases], in their order.
func DrawCases() (names []string) {
	for _, c := range drawCases {
		names = append(names, c.name)
	}
	return names
}

// askedSide is the side the cases ask for: large enough to judge a picture by, small enough to be quick.
const askedSide = 400

func (r *run) side() uint32 { return min(r.caps.GetDrawing().GetMaxSide(), askedSide) }

// tryPages is a file of these pages, or nil when the maker cannot make one of the kinds.
func (r *run) tryPages(pages ...Page) []byte {
	d, ok := r.files.(Drawable)
	if !ok {
		r.fatalf("the driver names drawing, and the kit's maker of %s makes no pages (Drawable)", r.files.MediaType())
	}
	return made[[]byte](r)(d.Pages(pages))
}

func (r *run) pages(pages ...Page) []byte {
	data := r.tryPages(pages...)
	if data == nil {
		r.skip("the kit cannot make such a page of this kind")
	}
	return data
}

func scans(n int) []Page {
	pages := make([]Page, n)
	for i := range pages {
		pages[i] = Page{Kind: PageScan}
	}
	return pages
}

func (r *run) drawSource(size int, side uint32, pages ...uint32) *convertv1alpha1.DrawSource {
	return &convertv1alpha1.DrawSource{Source: r.source(size), Pages: pages, MaxSide: side}
}

// sendDraw asks once, as a good host does.
func (r *run) sendDraw(ctx context.Context, ask *convertv1alpha1.DrawSource, data []byte) (*convertv1alpha1.DrawResponse, error) {
	return convert.SendDraw(ctx, r.c, ask, reader(data))
}

// patientDraw tries a call of Draw again while the driver says busy.
func (r *run) patientDraw(call func(context.Context) (*convertv1alpha1.DrawResponse, error)) (*convertv1alpha1.DrawResponse, error) {
	end := time.Now().Add(r.o.BusyWait)
	for {
		ctx, cancel := r.callContext()
		res, err := call(ctx)
		cancel()
		if !isBusy(err) || time.Now().After(end) {
			return res, err
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (r *run) draw(data []byte, side uint32, pages ...uint32) (*convertv1alpha1.DrawResponse, error) {
	return r.patientDraw(func(ctx context.Context) (*convertv1alpha1.DrawResponse, error) {
		return r.sendDraw(ctx, r.drawSource(len(data), side, pages...), data)
	})
}

// rawDraw sends exactly these messages and takes the answer.
func (r *run) rawDraw(msgs ...*convertv1alpha1.DrawRequest) (*convertv1alpha1.DrawResponse, error) {
	return r.patientDraw(func(ctx context.Context) (*convertv1alpha1.DrawResponse, error) {
		stream := r.c.Draw(ctx)
		for _, m := range msgs {
			if stream.Send(m) != nil {
				break // the answer says why
			}
		}
		res, err := stream.CloseAndReceive()
		if err != nil {
			return nil, err
		}
		return res.Msg, nil
	})
}

func drawSourceMessage(s *convertv1alpha1.DrawSource) *convertv1alpha1.DrawRequest {
	return &convertv1alpha1.DrawRequest{Content: &convertv1alpha1.DrawRequest_Source{Source: s}}
}

func drawChunkMessage(b []byte) *convertv1alpha1.DrawRequest {
	return &convertv1alpha1.DrawRequest{Content: &convertv1alpha1.DrawRequest_Chunk{Chunk: b}}
}

// drawing is what a file's pages came out as.
type drawing struct {
	pictures map[uint32]image.Image
	blank    []uint32
	failed   map[uint32]string
}

// answer holds one answer of Draw to the contract and adds it to got: it covers a first part of the pages asked, at least one, each
// once and in order.
func (r *run) answer(res *convertv1alpha1.DrawResponse, side uint32, asked []uint32, got *drawing) {
	settings := r.caps.GetDrawing()
	var covered, last []uint32
	rising := func(list []uint32) {
		if !slices.IsSorted(list) {
			r.errorf("the pages %v of an answer are not in order", list)
		}
		covered = append(covered, list...)
	}
	var total uint64
	for _, p := range res.GetPictures() {
		last = append(last, p.GetPage())
		total += uint64(len(p.GetData()))
		if p.GetMediaType() != convert.PictureType || !slices.Contains(settings.GetMediaTypes(), p.GetMediaType()) {
			r.errorf("page %d: a picture of %q", p.GetPage(), p.GetMediaType())
		}
		img, err := png.Decode(reader(p.GetData()))
		if err != nil {
			r.fatalf("page %d: the picture is no PNG: %w", p.GetPage(), err)
		}
		b := img.Bounds()
		if b.Dx() != int(p.GetWidth()) || b.Dy() != int(p.GetHeight()) {
			r.errorf("page %d: %d by %d, the answer says %d by %d", p.GetPage(), b.Dx(), b.Dy(), p.GetWidth(), p.GetHeight())
		}
		longer := uint32(max(b.Dx(), b.Dy())) //nolint:gosec // a picture's side
		if side != 0 && longer != side || longer > settings.GetMaxSide() {
			r.errorf("page %d: the longer side is %d, asked %d (0: the default), the most %d", p.GetPage(), longer, side, settings.GetMaxSide())
		}
		got.pictures[p.GetPage()] = img
	}
	rising(last)
	rising(res.GetBlankPages())
	got.blank = append(got.blank, res.GetBlankPages()...)
	var failed []uint32
	for _, f := range res.GetFailedPages() {
		failed = append(failed, f.GetPage())
		if f.GetReason() != convert.FailedPageLoad && f.GetReason() != convert.FailedPicture {
			r.errorf("page %d failed with the reason %q", f.GetPage(), f.GetReason())
		}
		got.failed[f.GetPage()] = f.GetReason()
	}
	rising(failed)
	slices.Sort(covered)
	if len(covered) == 0 || len(covered) > len(asked) || !slices.Equal(covered, asked[:len(covered)]) {
		r.fatalf("an answer covers the pages %v of %v asked: want a first part of them, each once", covered, asked)
	}
	if total > settings.GetBytes() {
		r.errorf("%d bytes of pictures, the most is %d", total, settings.GetBytes())
	}
	if !same(res.GetEngine(), r.caps.GetEngine()) || res.GetBuild() != r.caps.GetBuild() {
		r.errorf("the engine %v and build %q of a drawing are not those of Capabilities", res.GetEngine(), res.GetBuild())
	}
}

func same(a, b *convertv1alpha1.Engine) bool {
	return a.GetName() == b.GetName() && a.GetVersion() == b.GetVersion() && a.GetService() == b.GetService()
}

// drawAll draws the pages asked as a host does: what an answer does not cover is asked again.
func (r *run) drawAll(data []byte, side uint32, asked ...uint32) drawing {
	got := drawing{pictures: map[uint32]image.Image{}, failed: map[uint32]string{}}
	for left := asked; len(left) > 0; {
		ask := left[:min(len(left), max(int(r.caps.GetDrawing().GetPages()), 1))]
		res, err := r.draw(data, side, ask...)
		if err != nil {
			r.fatalf("drawing the pages %v: %w", ask, err)
		}
		r.answer(res, side, ask, &got)
		left = convert.Remaining(left, res)
	}
	return got
}

// The places of a picture the cases look at, in hundredths of its sides: the middle of the dark square of a scan, and the places as
// far from the other three corners.
var (
	upperLeft  = [2]int{15, 15}
	upperRight = [2]int{85, 15}
	lowerLeft  = [2]int{15, 85}
	lowerRight = [2]int{85, 85}
)

// look holds the picture of a page to be dark at some places and light at the others.
func (r *run) look(what string, got drawing, page uint32, dark ...[2]int) {
	img, ok := got.pictures[page]
	if !ok {
		r.errorf("%s: no picture of page %d", what, page)
		return
	}
	b := img.Bounds()
	for _, at := range [][2]int{upperLeft, upperRight, lowerLeft, lowerRight} {
		g, _ := color.GrayModel.Convert(img.At(b.Min.X+b.Dx()*at[0]/100, b.Min.Y+b.Dy()*at[1]/100)).(color.Gray)
		switch want := slices.Contains(dark, at); {
		case want && g.Y > 96:
			r.errorf("%s: light at %v of 100, want dark", what, at)
		case !want && g.Y < 160:
			r.errorf("%s: dark at %v of 100, want light", what, at)
		}
	}
}

func drawingLimits(r *run) {
	d := r.caps.GetDrawing()
	if !slices.Contains(d.GetMediaTypes(), convert.PictureType) {
		r.errorf("drawing.media_types %q holds no %s", d.GetMediaTypes(), convert.PictureType)
	}
	if d.GetMaxSide() == 0 || d.GetMaxSide() > convert.MaxDrawSide {
		r.errorf("drawing.max_side %d", d.GetMaxSide())
	}
	if d.GetPages() == 0 || d.GetPages() > convert.MaxDrawPages {
		r.errorf("drawing.pages %d", d.GetPages())
	}
	if d.GetBytes() == 0 || d.GetBytes() > convert.MaxDrawBytes {
		r.errorf("drawing.bytes %d", d.GetBytes())
	}
	if d.GetWallMs() == 0 {
		r.errorf("drawing.wall_ms is not set")
	}
}

// layer is a text of more than 32 characters.
const layer = "a text layer that lies over the picture of its page"

func marks(r *run) {
	pages := []Page{
		{Kind: PageScan}, {Kind: PageScan, Text: layer}, {Kind: PageScan, Text: "page 3"},
		{Kind: PageText, Text: layer}, {Kind: PageText}, {Kind: PageLines}, {Kind: PageLogo},
	}
	if most := int(r.caps.GetLimits().GetPages()); most > 0 && most < len(pages) {
		r.skip("the driver reads fewer pages than the file of this case has")
	}
	res := r.good("a file of pictures and text", r.pages(pages...))
	if got, want := res.GetPicturePages(), []uint32{1, 3}; !slices.Equal(got, want) {
		r.errorf("picture_pages %v, want %v", got, want)
	}
	if got, want := res.GetPictureTextPages(), []uint32{2}; !slices.Equal(got, want) {
		r.errorf("picture_text_pages %v, want %v", got, want)
	}
	if res.GetExtent().GetMarksCut() {
		r.errorf("marks_cut is set")
	}
}

func drawnInOrder(r *run) {
	// More pages than one answer may hold, when that is few: a host asks for the rest.
	n := min(r.caps.GetDrawing().GetPages()+2, 6)
	if r.onePart() {
		n = 1
	}
	data := r.pages(scans(int(n))...)
	var all []uint32
	for p := range n {
		all = append(all, p+1)
	}
	got := r.drawAll(data, r.side(), all...)
	for _, p := range all {
		r.look("a scan", got, p, upperLeft)
	}
	// The default side, and one page from the middle.
	r.drawAll(data, 0, (n+1)/2)
}

func asShown(r *run) {
	madeAny := false
	for _, c := range []struct {
		what string
		kind PageKind
		dark [][2]int
	}{
		{"a page that turns its scan", PageRotated, [][2]int{upperLeft}},
		{"a stamp over a scan", PageStamped, [][2]int{upperLeft, lowerRight}},
		{"a transparent picture", PageTransparent, [][2]int{upperLeft}},
	} {
		data := r.tryPages(Page{Kind: c.kind})
		if data == nil {
			continue
		}
		madeAny = true
		r.look(c.what, r.drawAll(data, r.side(), 1), 1, c.dark...)
	}
	if !madeAny {
		r.skip("the kit cannot make such pages of this kind")
	}
}

func blankPages(r *run) {
	if r.onePart() {
		r.skip("a file of this kind has one part")
	}
	got := r.drawAll(r.pages(Page{Kind: PageText}, Page{Kind: PageWhite}, Page{Kind: PageScan}), r.side(), 1, 2, 3)
	if !slices.Equal(got.blank, []uint32{1, 2}) || len(got.failed) != 0 || len(got.pictures) != 1 || got.pictures[3] == nil {
		r.errorf("blank_pages %v, failed %v, %d pictures: want the pages 1 and 2 blank and a picture of 3",
			got.blank, got.failed, len(got.pictures))
	}
}

func junkPicture(r *run) {
	if r.onePart() {
		r.skip("a file of this kind has one part")
	}
	got := r.drawAll(r.pages(Page{Kind: PageScan}, Page{Kind: PageJunk}, Page{Kind: PageScan}), r.side(), 1, 2, 3)
	if len(got.failed) != 1 || got.failed[2] != convert.FailedPicture || len(got.blank) != 0 || len(got.pictures) != 2 {
		r.errorf("failed %v, blank %v, %d pictures: want page 2 failed for its picture and pictures of the others",
			got.failed, got.blank, len(got.pictures))
	}
}

func hugePage(r *run) {
	got := r.drawAll(r.pages(Page{Kind: PageHuge}), r.side(), 1)
	r.look("a page of some metres", got, 1, upperLeft)
}

func bombPicture(r *run) {
	data := r.pages(Page{Kind: PageBomb})
	_, err := r.draw(data, r.side(), 1)
	r.refused("a picture too large to decode, on the first page asked", err, convert.ReasonBound)
	most := r.caps.GetDrawing().GetPages()
	if r.onePart() || most < 2 {
		return // one page a call: there is no answer that ends before a page
	}
	data = r.pages(Page{Kind: PageScan}, Page{Kind: PageBomb}, Page{Kind: PageScan})
	res, err := r.draw(data, r.side(), []uint32{1, 2, 3}[:min(most, 3)]...)
	if err != nil {
		r.fatalf("a picture too large to decode, after a good page: %w", err)
	}
	if len(res.GetPictures()) != 1 || res.GetPictures()[0].GetPage() != 1 || len(res.GetBlankPages())+len(res.GetFailedPages()) != 0 {
		r.errorf("the answer before a page too large holds %d pictures, blank %v, failed %v: want page 1 alone",
			len(res.GetPictures()), res.GetBlankPages(), res.GetFailedPages())
	}
	_, err = r.draw(data, r.side(), []uint32{2, 3}[:min(most-1, 2)]...)
	r.refused("the page too large, asked again", err, convert.ReasonBound)
	r.drawAll(data, r.side(), 3)
}

func drawSchema(r *run) {
	data := r.pages(scans(1)...)
	d := r.caps.GetDrawing()
	send := func(what string, change func(*convertv1alpha1.DrawSource)) {
		s := r.drawSource(len(data), r.side(), 1)
		change(s)
		_, err := r.rawDraw(drawSourceMessage(s), drawChunkMessage(data))
		r.refused(what, err, convert.ReasonSchema)
	}
	pages := func(p ...uint32) func(*convertv1alpha1.DrawSource) {
		return func(s *convertv1alpha1.DrawSource) { s.Pages = p }
	}
	send("no page", pages())
	send("page 0", pages(0))
	send("a page beyond the file", pages(2))
	send("a page and one beyond the file", pages(1, 2))
	send("a page twice", pages(1, 1))
	send("pages that do not rise", pages(2, 1))
	many := make([]uint32, d.GetPages()+1)
	for i := range many {
		many[i] = uint32(i + 1)
	}
	send("more pages than one call may name", pages(many...))
	send("a side over the most", func(s *convertv1alpha1.DrawSource) { s.MaxSide = d.GetMaxSide() + 1 })
	send("a first_page", func(s *convertv1alpha1.DrawSource) { s.Source.FirstPage = 1 })
	send("no media type", func(s *convertv1alpha1.DrawSource) { s.Source.MediaType = "" })
	send("fewer bytes than size", func(s *convertv1alpha1.DrawSource) { s.Source.Size++ })
	send("more bytes than size", func(s *convertv1alpha1.DrawSource) { s.Source.Size-- })
	s := drawSourceMessage(r.drawSource(len(data), 0, 1))
	_, err := r.rawDraw(drawChunkMessage(data))
	r.refused("a chunk first", err, convert.ReasonSchema)
	_, err = r.rawDraw(s, s, drawChunkMessage(data))
	r.refused("two sources", err, convert.ReasonSchema)
	_, err = r.rawDraw()
	r.refused("no message at all", err, convert.ReasonSchema)
}

// badDraws are the requests of Draw that a driver must refuse for their file, each with the word m in its content.
func (r *run) badDraws(m string) (bad []struct {
	what    string
	send    func() error
	reasons []string
}) {
	add := func(what string, send func() error, reasons ...string) {
		bad = append(bad, struct {
			what    string
			send    func() error
			reasons []string
		}{what, send, reasons})
	}
	file := func(what string, data []byte, reasons ...string) {
		add(what, func() error { _, err := r.draw(data, 0, 1); return err }, reasons...)
	}
	good := r.pages(Page{Kind: PageScan, Text: m})
	file("another kind", noKind(m), convert.ReasonKind)
	file("a truncated file", made[[]byte](r)(r.files.Truncated(m)), convert.ReasonBroken, convert.ReasonKind)
	file("a garbled file", made[[]byte](r)(r.files.Garbled(m)), convert.ReasonBroken, convert.ReasonKind)
	if data := made[[]byte](r)(r.files.Encrypted(m)); data != nil {
		file("an encrypted file", data, convert.ReasonEncrypted)
	}
	add("a media type that is not declared", func() error {
		s := r.drawSource(len(good), 0, 1)
		s.Source.MediaType = noMediaType
		_, err := r.rawDraw(drawSourceMessage(s), drawChunkMessage(good))
		return err
	}, convert.ReasonKind)
	add("an empty file", func() error {
		_, err := r.rawDraw(drawSourceMessage(r.drawSource(0, 0, 1)))
		return err
	}, convert.ReasonKind)
	add("a file over the input limit", func() error {
		size := r.caps.GetLimits().GetInputBytes() + 1
		head := good[:min(uint64(len(good)), size)]
		_, err := r.patientDraw(func(ctx context.Context) (*convertv1alpha1.DrawResponse, error) {
			s := r.drawSource(0, 0, 1)
			s.Source.Size = size
			return convert.SendDraw(ctx, r.c, s, io.MultiReader(reader(head), &filled{size - uint64(len(head))}))
		})
		return err
	}, convert.ReasonBound)
	return bad
}

func drawBadFiles(r *run) {
	for _, b := range r.badDraws(marker()) {
		r.refused(b.what, b.send(), b.reasons...)
	}
	r.drawAll(r.pages(scans(1)...), r.side(), 1)
}

func drawNoEcho(r *run) {
	m := marker()
	for _, b := range r.badDraws(m) {
		if err := b.send(); err != nil && holds(err, m) {
			r.errorf("%s: the refusal holds a word of the file", b.what)
		}
	}
}

func drawFurther(r *run) {
	reach := r.caps.GetData().GetReach()
	if reach <= convertv1alpha1.Reach_REACH_MACHINE {
		r.skip("the file stays on the machine, or the driver does not say")
	}
	data := r.pages(scans(1)...)
	for what, allowed := range map[string]convertv1alpha1.Reach{"no reach": 0, "a narrower reach": reach - 1} {
		s := r.drawSource(len(data), 0, 1)
		s.Source.AllowedReach = allowed
		_, err := r.rawDraw(drawSourceMessage(s))
		r.refused("a source that names "+what, err, convert.ReasonReach)
	}
}

// drawUpload is a call of Draw that is open, with half of its file sent.
type drawUpload struct {
	stream *connect.ClientStreamForClient[convertv1alpha1.DrawRequest, convertv1alpha1.DrawResponse]
	rest   []byte
}

// finishDraws sends the rest of the held uploads and takes their answers.
func (r *run) finishDraws(held []drawUpload) {
	var wg sync.WaitGroup
	for _, u := range held {
		wg.Go(func() {
			_ = u.stream.Send(drawChunkMessage(u.rest)) // the answer says why
			_, err := u.stream.CloseAndReceive()
			class, _ := convert.Classify(err)
			if err == nil || isBusy(err) || class == convert.Unexplained && connect.CodeOf(err) == connect.CodeDeadlineExceeded {
				return
			}
			r.errorf("a draw that was held open: %w", err)
		})
	}
	wg.Wait()
}

// probeDraw draws one page, once, and reports whether the driver said busy. Any other failure is a fault.
func (r *run) probeDraw(data []byte, what string) (busy bool) {
	ctx, cancel := r.callContext()
	defer cancel()
	res, err := r.sendDraw(ctx, r.drawSource(len(data), r.side(), 1), data)
	switch {
	case isBusy(err):
		return true
	case err != nil:
		r.fatalf("a draw %s: %w", what, err)
	case len(res.GetPictures()) != 1:
		r.fatalf("a draw %s: %d pictures of one page", what, len(res.GetPictures()))
	}
	return false
}

// fillDraws opens uploads of Draw, each with half of data, until the driver says busy to a further draw, as [run.fill] does for
// Convert. A timeout that is not 0 is named to the driver by hand.
func (r *run) fillDraws(ctx context.Context, data []byte, timeout time.Duration) []drawUpload {
	if !r.fillable() {
		r.skip("the driver has more places than the kit fills")
	}
	end := time.Now().Add(r.wait())
	for pause := 5 * time.Millisecond; ; pause = min(2*pause, time.Second) {
		var held []drawUpload
		for range r.places() {
			stream := r.c.Draw(ctx)
			if timeout != 0 {
				stream.RequestHeader().Set("Connect-Timeout-Ms", strconv.FormatInt(timeout.Milliseconds(), 10))
			}
			if stream.Send(drawSourceMessage(r.drawSource(len(data), r.side(), 1))) == nil {
				_ = stream.Send(drawChunkMessage(data[:len(data)/2]))
			}
			held = append(held, drawUpload{stream, data[len(data)/2:]})
		}
		time.Sleep(pause)
		if func() (busy bool) {
			defer func() {
				if !busy {
					r.finishDraws(held)
				}
			}()
			return r.probeDraw(data, "while uploads are held open")
		}() {
			return held
		}
		if time.Now().After(end) {
			r.fatalf("with every place held by an upload of Draw, the driver never said busy to a further one")
		}
		timeout *= 2
	}
}

// drawFreed waits until the driver draws again.
func (r *run) drawFreed(data []byte, what string) {
	end := time.Now().Add(r.wait())
	for r.probeDraw(data, what) {
		if time.Now().After(end) {
			r.fatalf("a draw %s: the driver stays busy", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func drawCancelled(r *run) {
	data := r.pages(scans(1)...)
	for range 2 {
		ctx, cancel := r.callContext()
		victim, give := context.WithCancel(ctx)
		r.fillDraws(victim, data, 0)
		give() // the requests are not closed: the cancellation releases the calls
		r.drawFreed(data, "after draws that were cancelled while their bytes were sent")
		cancel()
	}
}

// drawCancelledDrawing cancels calls of Draw whose requests are closed, so that the engine draws or is about to, at places spread
// over the whole life of a call, as cancelledConverting does for Convert. The driver is free again after each, and draws.
func drawCancelledDrawing(r *run) {
	n := uint32(1)
	if !r.onePart() {
		n = min(r.caps.GetDrawing().GetPages(), 4)
	}
	data := r.pages(scans(int(n))...)
	asked := make([]uint32, n)
	for i := range asked {
		asked[i] = uint32(i + 1)
	}
	took, _ := r.drawingOnce(data, asked, nil, 0)
	for _, at := range cancelPoints {
		if at.held && !r.fillable() {
			continue
		}
		for range 10 { // again while the call found no place
			now, placed := r.drawingOnce(data, asked, &at, took)
			if now > 0 {
				took = now
			}
			if placed {
				break
			}
		}
	}
	r.drawAll(data, r.side(), asked...)
}

// drawingOnce makes one call of Draw and cancels it at its point, or not at all, with every other place held. It returns how long the
// call took when it was answered, and whether it found a place.
func (r *run) drawingOnce(data []byte, asked []uint32, at *cancelAt, took time.Duration) (answered time.Duration, placed bool) {
	const what = "after a draw that was cancelled while the engine drew"
	ctx, cancel := r.callContext()
	defer cancel()
	if r.fillable() {
		held := r.fillDraws(ctx, data, 0)
		r.finishDraws(held[:1])
		defer r.finishDraws(held[1:])
	}
	victim, give := context.WithCancel(ctx)
	defer give()
	stream := r.c.Draw(victim)
	if stream.Send(drawSourceMessage(r.drawSource(len(data), r.side(), asked...))) == nil {
		_ = stream.Send(drawChunkMessage(data))
	}
	start := time.Now()
	done := make(chan error, 1)
	go func() {
		_, err := stream.CloseAndReceive()
		done <- err
	}()
	var err error
	var later <-chan time.Time
	if at != nil {
		for at.held && len(done) == 0 && !r.probeDraw(data, "beside a call that draws") {
			time.Sleep(time.Millisecond)
		}
		later = time.After(took * at.num / at.den)
	}
	select {
	case err = <-done:
	case <-later:
		give()
		err = <-done
	}
	switch {
	case err == nil:
		answered = time.Since(start)
	case isBusy(err):
		return 0, false
	case victim.Err() == nil:
		r.fatalf("a draw whose request was closed: %w", err)
	}
	if !r.fillable() {
		time.Sleep(settle)
	}
	r.drawFreed(data, what)
	r.drawFreed(data, what)
	return answered, true
}

func drawStalled(r *run) {
	data := r.pages(scans(1)...)
	ctx, cancel := context.WithCancel(context.WithoutCancel(r.ctx))
	defer cancel()
	held := r.fillDraws(ctx, data, stallTimeout)
	defer r.finishDraws(held)
	time.Sleep(stallTimeout)
	r.drawFreed(data, "after the deadline of hosts that stopped sending")
}

func manyDraws(r *run) {
	data := r.pages(scans(1)...)
	answered := 0
	var mu sync.Mutex
	judge := func(res *convertv1alpha1.DrawResponse, err error) {
		switch {
		case err == nil && len(res.GetPictures()) == 1:
			mu.Lock()
			answered++
			mu.Unlock()
		case err == nil:
			r.errorf("an answer without the picture of the page")
		case isBusy(err) && connect.CodeOf(err) == connect.CodeResourceExhausted:
		default:
			r.errorf("among many draws: %w", err)
		}
	}
	ctx, cancel := r.callContext()
	defer cancel()
	var wg sync.WaitGroup
	for range max(16, 2*r.places()) {
		wg.Go(func() {
			judge(r.sendDraw(ctx, r.drawSource(len(data), r.side(), 1), data))
		})
	}
	wg.Wait()
	if answered == 0 {
		r.errorf("not one of the draws was answered")
	}
	r.drawAll(data, r.side(), 1)
}
