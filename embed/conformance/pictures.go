package conformance

// The cases of a driver that takes pictures (record 0088). The kit draws its own pictures.

import (
	"bytes"
	"context"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"atoom.id/embed"
	embedv1alpha1 "atoom.id/embed/gen/atoom/embed/v1alpha1"
)

const failedPictureCase = "a_failed_picture_check_denies_pictures_only"

const (
	mediaPNG  = "image/png"
	mediaJPEG = "image/jpeg"
)

var pictureCases = []testCase{
	{name: "a_picture_has_a_vector_of_the_form", run: pictureForm},
	{name: "a_large_picture_is_made_smaller", run: largePicture},
	{name: "a_bad_picture_is_refused_in_its_item", run: badPicture},
	{name: "a_picture_over_a_limit_is_bound", run: pictureLimits},
	{name: "a_wrong_picture_request_is_schema", run: wrongPictureRequest},
	{name: "a_wider_reach_than_allowed_is_refused_for_a_picture", run: widerReachPicture},
	{name: "a_picture_takes_a_place_of_documents", run: picturePlace},
	{name: "a_refusal_holds_nothing_of_a_picture", run: nothingEchoedPicture},
	{name: failedPictureCase, run: deniedPictures},
}

// drawn is a picture of w by h with a slope of colours, as image/png writes it.
func drawn(w, h int, kind string) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetRGBA(x, y, color.RGBA{R: uint8(x * 255 / w), G: uint8(y * 255 / h), B: 128, A: 255}) //nolint:gosec // below 256
		}
	}
	var b bytes.Buffer
	var err error
	if kind == mediaJPEG {
		err = jpeg.Encode(&b, img, nil)
	} else {
		err = png.Encode(&b, img)
	}
	if err != nil {
		panic(err) // a picture in memory is always written
	}
	return b.Bytes()
}

// claims is a PNG whose header names a size of w by h.
func claims(w, h uint32) []byte {
	b := drawn(minSide, minSide, mediaPNG)
	// The signature, then the chunk IHDR: its length, its name, the width and the height, five more bytes and the CRC.
	binary.BigEndian.PutUint32(b[16:], w)
	binary.BigEndian.PutUint32(b[20:], h)
	binary.BigEndian.PutUint32(b[29:], crc32.ChecksumIEEE(b[12:29]))
	return b
}

// minSide is the side of the smallest picture that a driver embeds.
const minSide = embed.MinPictureSide

// source is the source of a good call with a picture.
func (r *run) source(data []byte, mediaType string) *embedv1alpha1.Source {
	return &embedv1alpha1.Source{
		Size: uint64(len(data)), MediaType: mediaType, AllowedReach: r.caps.GetData().GetReach(),
		AllowedRegions: r.caps.GetData().GetRegions(),
	}
}

// sendPicture tries again while the driver says busy.
func (r *run) sendPicture(src *embedv1alpha1.Source, data []byte) (*embedv1alpha1.EmbedPictureResponse, error) {
	end := time.Now().Add(r.o.BusyWait)
	for {
		res, err := r.pictureOnce(r.ctx, src, bytes.NewReader(data))
		if _, reason := embed.Classify(err); err == nil || reason != embed.ReasonBusy || time.Now().After(end) {
			return res, err
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (r *run) pictureOnce(ctx context.Context, src *embedv1alpha1.Source, data io.Reader) (*embedv1alpha1.EmbedPictureResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, r.o.CallTimeout)
	defer cancel()
	return embed.SendPicture(ctx, r.client, src, data)
}

// picture is the answer to a good call with a picture.
func (r *run) picture(data []byte, mediaType string) *embedv1alpha1.EmbedPictureResponse {
	res, err := r.sendPicture(r.source(data, mediaType), data)
	if err != nil {
		r.fatalf("a good picture: %v", err)
	}
	return res
}

func pictureForm(r *run) {
	for _, kind := range []string{mediaPNG, mediaJPEG} {
		data := drawn(64, 48, kind)
		res := r.picture(data, kind)
		v := res.GetItem().GetVector().GetValues()
		var sum float64
		for _, x := range v {
			sum += float64(x) * float64(x)
		}
		if len(v) != int(r.caps.GetDimensions()) || !(math.Abs(math.Sqrt(sum)-1) < 1e-3) {
			r.fatalf("%s: %d values of length %g (refused %q)", kind, len(v), math.Sqrt(sum), res.GetItem().GetRefused())
		}
		if res.GetSpace() != r.caps.GetSpace() || res.GetBuild() != r.caps.GetBuild() || res.GetDimensions() != r.caps.GetDimensions() {
			r.errorf("%s: space, build or dimensions are not those of Capabilities", kind)
		}
		if !proto.Equal(res.GetEngine(), r.caps.GetEngine()) || res.GetUsage() == nil || res.GetShrunk() != nil {
			r.errorf("%s: engine %v, usage %v, shrunk %v", kind, res.GetEngine(), res.GetUsage(), res.GetShrunk())
		}
		if cosine(v, r.picture(data, kind).GetItem().GetVector().GetValues()) < sameText {
			r.errorf("%s: the same picture twice gives two vectors", kind)
		}
	}
}

func largePicture(r *run) {
	l := r.caps.GetLimits()
	side := int(l.GetSendPixelsSide())
	w, h := side+minSide, 2*minSide
	if uint64(w)*uint64(h) > l.GetPicturePixels() || side < 2*minSide {
		r.skipf("no picture over send_pixels_side fits picture_pixels")
	}
	res := r.picture(drawn(w, h, mediaPNG), mediaPNG)
	s := res.GetShrunk()
	if res.GetItem().GetVector() == nil || s.GetWidth() != uint32(w) || s.GetHeight() != uint32(h) || int(s.GetSentWidth()) != side || //nolint:gosec // small
		s.GetSentHeight() == 0 || s.GetSentHeight() > s.GetHeight() {
		r.errorf("a picture of %d by %d: refused %q, shrunk %v", w, h, res.GetItem().GetRefused(), s)
	}
}

func badPicture(r *run) {
	l := r.caps.GetLimits()
	whole := drawn(64, 48, mediaPNG)
	for what, tc := range map[string]struct {
		data   []byte
		reason string
	}{
		"no picture":          {[]byte("this is no picture"), embed.ReasonBroken},
		"half a picture":      {whole[:len(whole)/2], embed.ReasonBroken},
		"a picture of 1 by 1": {drawn(1, 1, mediaPNG), embed.ReasonBroken},
		"a narrow picture":    {drawn(100, minSide-1, mediaPNG), embed.ReasonBroken},
		"too many pixels":     {claims(uint32(min(l.GetPicturePixels()/minSide+1, 1<<30)), minSide), embed.ReasonBound},
	} {
		res, err := r.sendPicture(r.source(tc.data, mediaPNG), tc.data)
		switch {
		case err != nil:
			r.errorf("%s: %v, want an item refused %s", what, err, tc.reason)
		case res.GetItem().GetRefused() != tc.reason || res.GetItem().GetVector() != nil || res.GetSpace() != r.caps.GetSpace():
			r.errorf("%s: refused %q, want %s", what, res.GetItem().GetRefused(), tc.reason)
		}
	}
	if res := r.picture(drawn(minSide, minSide, mediaPNG), mediaPNG); res.GetItem().GetVector() == nil {
		r.errorf("a picture of %d by %d is refused %q", minSide, minSide, res.GetItem().GetRefused())
	}
}

// zeros is as many zero bytes as are read.
type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func pictureLimits(r *run) {
	size := r.caps.GetLimits().GetPictureBytes() + 1
	src := r.source(nil, mediaPNG)
	src.Size = size
	end := time.Now().Add(r.o.BusyWait)
	for {
		_, err := r.pictureOnce(r.ctx, src, io.LimitReader(zeros{}, int64(size))) //nolint:gosec // a limit of a driver
		if _, reason := embed.Classify(err); reason == embed.ReasonBusy && time.Now().Before(end) {
			continue
		}
		r.refused("a byte over picture_bytes", err, embed.ReasonBound)
		return
	}
}

// stream sends the messages as they are, then closes.
func (r *run) stream(messages ...*embedv1alpha1.EmbedPictureRequest) error {
	ctx, cancel := context.WithTimeout(r.ctx, r.o.CallTimeout)
	defer cancel()
	s := r.client.EmbedPicture(ctx)
	for _, m := range messages {
		if s.Send(m) != nil {
			break // the driver answered: the answer says why
		}
	}
	_, err := s.CloseAndReceive()
	return err
}

func head(s *embedv1alpha1.Source) *embedv1alpha1.EmbedPictureRequest {
	return &embedv1alpha1.EmbedPictureRequest{Content: &embedv1alpha1.EmbedPictureRequest_Source{Source: s}}
}

func chunk(b []byte) *embedv1alpha1.EmbedPictureRequest {
	return &embedv1alpha1.EmbedPictureRequest{Content: &embedv1alpha1.EmbedPictureRequest_Chunk{Chunk: b}}
}

func wrongPictureRequest(r *run) {
	data := drawn(64, 48, mediaPNG)
	with := func(change func(*embedv1alpha1.Source)) []*embedv1alpha1.EmbedPictureRequest {
		s := r.source(data, mediaPNG)
		change(s)
		return []*embedv1alpha1.EmbedPictureRequest{head(s), chunk(data)}
	}
	good := head(r.source(data, mediaPNG))
	for what, messages := range map[string][]*embedv1alpha1.EmbedPictureRequest{
		"no message":      nil,
		"bytes first":     {chunk(data), good},
		"two sources":     {good, good, chunk(data)},
		"no reach":        with(func(s *embedv1alpha1.Source) { s.AllowedReach = 0 }),
		"no media type":   with(func(s *embedv1alpha1.Source) { s.MediaType = "" }),
		"another type":    with(func(s *embedv1alpha1.Source) { s.MediaType = "image/gif" }),
		"no size":         with(func(s *embedv1alpha1.Source) { s.Size = 0 }),
		"fewer bytes":     with(func(s *embedv1alpha1.Source) { s.Size += 10 }),
		"more bytes":      {good, chunk(append(slices.Clone(data), 0))},
		"no bytes at all": {good},
	} {
		end := time.Now().Add(r.o.BusyWait)
		for {
			err := r.stream(messages...)
			if _, reason := embed.Classify(err); reason == embed.ReasonBusy && time.Now().Before(end) {
				time.Sleep(20 * time.Millisecond)
				continue
			}
			r.refused(what, err, embed.ReasonSchema)
			break
		}
	}
}

func widerReachPicture(r *run) {
	reach := r.caps.GetData().GetReach()
	if reach == embedv1alpha1.Reach_REACH_MACHINE {
		r.skipf("the driver's reach is the machine: no call allows less")
	}
	data := drawn(64, 48, mediaPNG)
	src := r.source(data, mediaPNG)
	src.AllowedReach = reach - 1
	_, err := r.sendPicture(src, data)
	r.refused("a narrower allowed_reach", err, embed.ReasonReach)
	if reach == embedv1alpha1.Reach_REACH_HOSTED {
		src = r.source(data, mediaPNG)
		src.AllowedRegions = []string{"nowhere-1"}
		_, err = r.sendPicture(src, data)
		r.refused("other allowed_regions", err, embed.ReasonReach)
	}
}

// picturePlace takes every place of the documents and sends a picture: it is busy.
func picturePlace(r *run) {
	n := int(r.caps.GetLimits().GetConcurrency())
	if n > 8 {
		r.skipf("%d places: the case takes at most 8", n)
	}
	data := drawn(64, 48, mediaPNG)
	end := time.Now().Add(r.o.BusyWait)
	for {
		var wg sync.WaitGroup
		var held []*later
		for range n {
			held = append(held, r.start(&wg, r.bulk(document)))
		}
		time.Sleep(overlap)
		_, extra := r.pictureOnce(r.ctx, r.source(data, mediaPNG), bytes.NewReader(data))
		wg.Wait()
		shortest := time.Duration(math.MaxInt64)
		var bad error
		for _, c := range held {
			shortest = min(shortest, c.took)
			if c.err != nil {
				bad = c.err
			}
		}
		if bad != nil {
			if _, reason := embed.Classify(bad); reason == embed.ReasonBusy && time.Now().Before(end) {
				continue
			}
			r.errorf("a call within the places: %v", bad)
			return
		}
		switch _, reason := embed.Classify(extra); {
		case reason == embed.ReasonBusy:
			r.refused("a picture beside the documents", extra, embed.ReasonBusy)
		case extra != nil:
			r.errorf("a picture beside the documents: %v", extra)
		case shortest < tooShort:
			r.skipf("the documents took %v: too short to take every place", shortest)
		default:
			r.errorf("a picture beside the documents is answered, with every place of them taken")
		}
		return
	}
}

func nothingEchoedPicture(r *run) {
	const secret = "s3cret-mark-92"
	data := []byte(strings.Repeat(secret, 8))
	for what, src := range map[string]*embedv1alpha1.Source{
		"another type": r.source(data, secret),
		"no reach":     {Size: uint64(len(data)), MediaType: mediaPNG, AllowedRegions: []string{secret}},
	} {
		if _, err := r.sendPicture(src, data); err == nil {
			r.errorf("%s: answered", what)
		} else if strings.Contains(err.Error(), secret) {
			r.errorf("%s: the refusal repeats the request", what)
		}
	}
	res, err := r.sendPicture(r.source(data, mediaPNG), data)
	switch {
	case err != nil && strings.Contains(err.Error(), secret):
		r.errorf("a bad picture: the refusal repeats it")
	case err == nil && strings.Contains(res.GetItem().GetRefused(), secret):
		r.errorf("a refused item repeats its picture")
	}
}

// deniedPicture holds that a picture is denied after a failed check.
func (r *run) deniedPicture(data []byte) error {
	_, err := r.sendPicture(r.source(data, mediaPNG), data)
	if _, reason := embed.Classify(err); reason != embed.ReasonDenied || connect.CodeOf(err) != connect.CodePermissionDenied {
		r.errorf("a picture after a failed check: %v, want denied", err)
	}
	return err
}

func deniedPictures(r *run) {
	if !r.o.FailedPictureCheck {
		r.skipf("the driver was not started with a picture check that fails")
	}
	if got := r.caps.GetPictureCheck(); got != embedv1alpha1.SpaceCheck_SPACE_CHECK_FAILED {
		r.errorf("picture_check %v after a picture, want failed", got)
	}
	data := drawn(64, 48, mediaPNG)
	for range 2 {
		if _, ok := embed.AttemptOf(r.deniedPicture(data)); !ok {
			r.errorf("a denial after a failed picture check has no attempt")
		}
		_ = r.deniedPicture(drawn(1, 1, mediaPNG))
		r.answer(r.request(document, "a text"))
	}
	after, err := r.capabilities()
	if err != nil || after.GetPictureCheck() != embedv1alpha1.SpaceCheck_SPACE_CHECK_FAILED ||
		after.GetSpaceCheck() == embedv1alpha1.SpaceCheck_SPACE_CHECK_FAILED {
		r.errorf("after it: picture_check %v, space_check %v, %v", after.GetPictureCheck(), after.GetSpaceCheck(), err)
	}
}
