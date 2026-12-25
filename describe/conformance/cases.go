package conformance

import (
	"bytes"
	"context"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"slices"
	"strings"
	"time"
	"unicode"

	"connectrpc.com/connect"

	"atoom.id/describe"
	describev1alpha1 "atoom.id/describe/gen/atoom/describe/v1alpha1"
)

var cases = []testCase{
	{"capabilities_are_set", capabilities},
	{"a_picture_is_described", described},
	{"an_answer_that_had_hints_says_so", hinted},
	{"a_large_picture_is_shrunk_and_the_answer_says_so", shrunk},
	{"a_wrong_stream_is_schema", wrongStream},
	{"a_wrong_kind_is_kind", wrongKind},
	{"a_broken_picture_is_broken", brokenPicture},
	{"over_a_limit_is_bound", overLimits},
	{"a_wider_reach_than_allowed_is_refused", widerReach},
	{"a_call_while_every_place_is_taken_is_busy", busy},
	{"a_call_that_is_given_up_leaves_the_driver_working", givenUp},
	{"a_refusal_holds_nothing_of_the_request", nothingEchoed},
}

const (
	pngType  = "image/png"
	jpegType = "image/jpeg"
)

// drawing is a picture of two colours.
func drawing(w, h int) image.Image {
	m := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			c := color.RGBA{R: 200, G: 30, B: 30, A: 255}
			if x > w/2 {
				c = color.RGBA{R: 30, G: 30, B: 200, A: 255}
			}
			m.SetRGBA(x, y, c)
		}
	}
	return m
}

func (r *run) picture(mediaType string, w, h int) []byte {
	var b bytes.Buffer
	var err error
	if mediaType == jpegType {
		err = jpeg.Encode(&b, drawing(w, h), nil)
	} else {
		err = png.Encode(&b, drawing(w, h))
	}
	if err != nil {
		r.fatalf("make a picture: %v", err)
	}
	return b.Bytes()
}

// claims is a small PNG whose header says w by h pixels.
func claims(w, h uint32) []byte {
	ihdr := binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32([]byte("IHDR"), w), h)
	ihdr = append(ihdr, 8, 2, 0, 0, 0)
	b := binary.BigEndian.AppendUint32([]byte("\x89PNG\r\n\x1a\n"), 13)
	b = append(b, ihdr...)
	return binary.BigEndian.AppendUint32(b, crc32.ChecksumIEEE(ihdr))
}

// source is a good source of the bytes.
func (r *run) source(mediaType string, data []byte) *describev1alpha1.Source {
	return &describev1alpha1.Source{
		Size: uint64(len(data)), MediaType: mediaType, AllowedReach: r.caps.GetData().GetReach(),
		AllowedRegions: r.caps.GetData().GetRegions(),
	}
}

// send describes a picture, and tries again while the driver says busy.
func (r *run) send(src *describev1alpha1.Source, data []byte) (*describev1alpha1.DescribeResponse, error) {
	end := time.Now().Add(r.o.BusyWait)
	for {
		ctx, cancel := context.WithTimeout(r.ctx, r.o.CallTimeout)
		res, err := describe.Send(ctx, r.client, src, bytes.NewReader(data))
		cancel()
		if _, reason := describe.Classify(err); err == nil || reason != describe.ReasonBusy || time.Now().After(end) {
			return res, err
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (r *run) answer(src *describev1alpha1.Source, data []byte) *describev1alpha1.DescribeResponse {
	res, err := r.send(src, data)
	if err != nil {
		r.fatalf("a good picture: %v", err)
	}
	return res
}

// refused holds an error to its reason and code. None of the kit's wrong requests may reach a model, so none has an attempt.
func (r *run) refused(what string, err error, reason string) {
	codes := map[string]connect.Code{
		describe.ReasonSchema: connect.CodeInvalidArgument, describe.ReasonBusy: connect.CodeResourceExhausted,
		describe.ReasonBound: connect.CodeFailedPrecondition, describe.ReasonKind: connect.CodeFailedPrecondition,
		describe.ReasonBroken: connect.CodeFailedPrecondition, describe.ReasonReach: connect.CodeFailedPrecondition,
	}
	_, got := describe.Classify(err)
	switch {
	case err == nil:
		r.errorf("%s: answered, not refused with %s", what, reason)
	case got != reason || connect.CodeOf(err) != codes[reason]:
		r.errorf("%s: %v, want %s", what, err, reason)
	}
	if _, ok := describe.AttemptOf(err); ok {
		r.errorf("%s: an attempt, though nothing may have been sent to a model", what)
	}
}

// stream sends the messages as they are, and returns the outcome.
func (r *run) stream(messages ...*describev1alpha1.DescribeRequest) error {
	ctx, cancel := context.WithTimeout(r.ctx, r.o.CallTimeout)
	defer cancel()
	s := r.client.Describe(ctx)
	for _, m := range messages {
		if s.Send(m) != nil {
			break
		}
	}
	_, err := s.CloseAndReceive()
	return err
}

func sourceMessage(s *describev1alpha1.Source) *describev1alpha1.DescribeRequest {
	return &describev1alpha1.DescribeRequest{Content: &describev1alpha1.DescribeRequest_Source{Source: s}}
}

func chunkMessage(b []byte) *describev1alpha1.DescribeRequest {
	return &describev1alpha1.DescribeRequest{Content: &describev1alpha1.DescribeRequest_Chunk{Chunk: b}}
}

func capabilities(r *run) {
	c := r.caps
	if !slices.Contains(c.GetPictureTypes(), pngType) || !slices.Contains(c.GetPictureTypes(), jpegType) {
		r.errorf("picture_types %v: a driver takes JPEG and PNG", c.GetPictureTypes())
	}
	if len(c.GetLanguages()) == 0 || slices.Contains(c.GetLanguages(), "") {
		r.errorf("languages %v", c.GetLanguages())
	}
	e := c.GetEngine()
	if e.GetName() == "" || e.GetVersion() == "" || e.GetModel() == "" || e.GetService() == "" || e.GetInstructions() == "" || !e.GetGenerated() {
		r.errorf("engine %v: name, version, model, service, instructions and generated are set", e)
	}
	if c.GetBuild() == "" {
		r.errorf("no build")
	}
	if reach := c.GetData().GetReach(); reach < describev1alpha1.Reach_REACH_MACHINE || reach > describev1alpha1.Reach_REACH_HOSTED {
		r.errorf("reach %v", reach)
	}
	l := c.GetLimits()
	if l.GetPictureBytes() == 0 || l.GetPicturePixels() == 0 || l.GetSendPixelsSide() == 0 || l.GetDescriptionBytes() == 0 ||
		l.GetTextSeenBytes() == 0 || l.GetWallMs() == 0 || l.GetConcurrency() == 0 {
		r.errorf("limits %v: each is set", l)
	}
}

// facts holds an answer to what every answer says.
func (r *run) facts(res *describev1alpha1.DescribeResponse) {
	l := r.caps.GetLimits()
	unclean := func(c rune) bool { return c != '\n' && c != '\t' && unicode.IsControl(c) }
	switch d := res.GetDescription(); {
	case strings.TrimSpace(d) == "":
		r.errorf("an empty description")
	case uint64(len(d)) > l.GetDescriptionBytes():
		r.errorf("a description over description_bytes")
	case strings.ContainsFunc(d, unclean) || strings.ContainsFunc(res.GetTextSeen(), unclean):
		r.errorf("a control character in the answer")
	}
	if uint64(len(res.GetTextSeen())) > l.GetTextSeenBytes() {
		r.errorf("a text_seen over text_seen_bytes")
	}
	if res.GetBuild() != r.caps.GetBuild() {
		r.errorf("build %q, Capabilities says %q", res.GetBuild(), r.caps.GetBuild())
	}
	e := res.GetEngine()
	if e.GetName() == "" || e.GetModel() == "" || e.GetInstructions() == "" || !e.GetGenerated() {
		r.errorf("engine %v", e)
	}
	if res.GetUsage() == nil {
		r.errorf("no usage")
	}
}

func described(r *run) {
	for _, mediaType := range []string{pngType, jpegType} {
		data := r.picture(mediaType, 64, 48)
		res := r.answer(r.source(mediaType, data), data)
		r.facts(res)
		if res.GetLanguage() != r.caps.GetLanguages()[0] {
			r.errorf("language %q, want the first of the driver's", res.GetLanguage())
		}
		if res.GetHintsGiven() {
			r.errorf("hints_given with no hints")
		}
		if res.GetShrunk() != nil {
			r.errorf("a small picture is said to be shrunk")
		}
	}
}

func hinted(r *run) {
	data := r.picture(pngType, 64, 48)
	src := r.source(pngType, data)
	src.Hints = "taken in a garden"
	res := r.answer(src, data)
	r.facts(res)
	if !res.GetHintsGiven() {
		r.errorf("the request had hints and the answer does not say so")
	}
}

func shrunk(r *run) {
	side := int(r.caps.GetLimits().GetSendPixelsSide())
	w, h := 2*side, 16
	data := r.picture(pngType, w, h)
	l := r.caps.GetLimits()
	if uint64(w*h) > l.GetPicturePixels() || uint64(len(data)) > l.GetPictureBytes() { //nolint:gosec // small
		r.skipf("no picture over send_pixels_side %d fits the other limits", side)
	}
	s := r.answer(r.source(pngType, data), data).GetShrunk()
	if s.GetWidth() != uint32(w) || s.GetSentWidth() == 0 || s.GetSentWidth() > uint32(side) { //nolint:gosec // small
		r.errorf("shrunk %v of a picture %d wide, send_pixels_side %d", s, w, side)
	}
}

func wrongStream(r *run) {
	data := r.picture(pngType, 16, 16)
	src := r.source(pngType, data)
	change := func(f func(*describev1alpha1.Source)) *describev1alpha1.DescribeRequest {
		s := r.source(pngType, data)
		f(s)
		return sourceMessage(s)
	}
	for what, messages := range map[string][]*describev1alpha1.DescribeRequest{
		"no message":       nil,
		"a chunk first":    {chunkMessage(data)},
		"an empty message": {{}},
		"a second source":  {sourceMessage(src), sourceMessage(src)},
		"too few bytes":    {sourceMessage(src), chunkMessage(data[:len(data)-1])},
		"too many bytes":   {sourceMessage(src), chunkMessage(data), chunkMessage([]byte{0})},
		"no reach":         {change(func(s *describev1alpha1.Source) { s.AllowedReach = 0 }), chunkMessage(data)},
		"no media type":    {change(func(s *describev1alpha1.Source) { s.MediaType = "" }), chunkMessage(data)},
	} {
		r.refused(what, r.stream(messages...), describe.ReasonSchema)
	}
}

func wrongKind(r *run) {
	data := r.picture(pngType, 16, 16)
	gif := r.source("image/gif", data)
	_, err := r.send(gif, data)
	r.refused("a media type that is not taken", err, describe.ReasonKind)
	_, err = r.send(r.source(pngType, nil), nil)
	r.refused("an empty picture", err, describe.ReasonKind)
	text := []byte("this is no picture at all")
	_, err = r.send(r.source(pngType, text), text)
	r.refused("bytes that are no picture", err, describe.ReasonKind)
	src := r.source(pngType, data)
	src.Language = "zz"
	_, err = r.send(src, data)
	r.refused("a language that is not listed", err, describe.ReasonKind)
}

func brokenPicture(r *run) {
	data := r.picture(pngType, 64, 64)
	data = data[:len(data)/2]
	_, err := r.send(r.source(pngType, data), data)
	r.refused("half a picture", err, describe.ReasonBroken)
}

func overLimits(r *run) {
	l := r.caps.GetLimits()
	data := r.picture(pngType, 16, 16)
	src := r.source(pngType, data)
	src.Size = l.GetPictureBytes() + 1
	r.refused("a size over picture_bytes, before its bytes", r.stream(sourceMessage(src)), describe.ReasonBound)
	huge := claims(1<<20, 1<<20)
	_, err := r.send(r.source(pngType, huge), huge)
	r.refused("a header that claims too many pixels", err, describe.ReasonBound)
	src = r.source(pngType, data)
	src.Hints = strings.Repeat("h", describe.MaxHintsBytes+1)
	_, err = r.send(src, data)
	r.refused("hints over their limit", err, describe.ReasonBound)
}

func widerReach(r *run) {
	reach := r.caps.GetData().GetReach()
	if reach == describev1alpha1.Reach_REACH_MACHINE {
		r.skipf("the driver's reach is the machine: no call allows less")
	}
	data := r.picture(pngType, 16, 16)
	src := r.source(pngType, data)
	src.AllowedReach = reach - 1
	_, err := r.send(src, data)
	r.refused("a narrower allowed_reach", err, describe.ReasonReach)
}

// hold takes one place of the driver with a call whose bytes never come, and returns the function that gives it up.
func (r *run) hold(data []byte) func() {
	ctx, cancel := context.WithCancel(r.ctx)
	s := r.client.Describe(ctx)
	if err := s.Send(sourceMessage(r.source(pngType, data))); err != nil {
		cancel()
		r.fatalf("the source of a call to be held: %v", err)
	}
	return func() {
		cancel()
		_, _ = s.CloseAndReceive()
	}
}

func busy(r *run) {
	n := r.caps.GetLimits().GetConcurrency()
	if n > 8 {
		r.skipf("concurrency %d: the case takes at most 8 places", n)
	}
	data := r.picture(pngType, 16, 16)
	var release []func()
	done := func() {
		for _, f := range release {
			f()
		}
		release = nil
	}
	defer done()
	// A held call takes its place only when the driver has read its source. A try that comes first takes that place itself, and
	// the held call is the one refused: so an answered try takes the places anew, and waits longer before the next one.
	end := time.Now().Add(r.o.BusyWait)
	for wait := 20 * time.Millisecond; ; wait = min(2*wait, time.Second) {
		for range n {
			release = append(release, r.hold(data))
		}
		time.Sleep(wait)
		ctx, cancel := context.WithTimeout(r.ctx, r.o.CallTimeout)
		_, err := describe.Send(ctx, r.client, r.source(pngType, data), bytes.NewReader(data))
		cancel()
		if _, reason := describe.Classify(err); reason == describe.ReasonBusy {
			r.refused("a call while every place is taken", err, describe.ReasonBusy)
			break
		}
		if time.Now().After(end) {
			r.errorf("%d calls hold their places, and one more is answered: %v", n, err)
			break
		}
		done()
	}
	done()
	r.answer(r.source(pngType, data), data)
}

func givenUp(r *run) {
	data := r.picture(pngType, 16, 16)
	for range r.caps.GetLimits().GetConcurrency() + 1 {
		if r.caps.GetLimits().GetConcurrency() > 8 {
			break
		}
		r.hold(data)()
	}
	r.answer(r.source(pngType, data), data)
}

func nothingEchoed(r *run) {
	const secret = "s3cret-mark-91"
	data := []byte("no picture " + secret)
	long := r.source(pngType, data)
	long.Hints = secret + strings.Repeat("h", describe.MaxHintsBytes)
	language := r.source(pngType, data)
	language.Language = secret
	mediaType := r.source("image/"+secret, data)
	for what, src := range map[string]*describev1alpha1.Source{
		"bytes": r.source(pngType, data), "hints": long, "language": language, "media type": mediaType,
	} {
		_, err := r.send(src, data)
		if err == nil {
			r.errorf("%s: answered", what)
		} else if strings.Contains(err.Error(), secret) {
			r.errorf("%s: the refusal repeats the request", what)
		}
	}
}
