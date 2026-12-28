package embed

// A picture is an input of embed (record 0088): one picture of a stream becomes one vector in the space of the texts. It takes a
// place of the documents, and has a check of its own against reference pictures.

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"connectrpc.com/connect"

	"atoom.id/common/refusal"
	embedv1alpha1 "atoom.id/embed/gen/atoom/embed/v1alpha1"
	"atoom.id/model"
	"atoom.id/model/picture"
)

// The limits of a picture of a driver whose host sets none.
const (
	DefaultPictureBytes  = 32 << 20
	DefaultPicturePixels = 52_000_000
	DefaultPictureSide   = 1024
)

// MinPictureSide is the least width and height, in pixels, of a picture that is embedded. A model gives a picture of one pixel a
// vector that looks fine and means nothing, so a smaller one is refused broken.
const MinPictureSide = 16

// PictureBackend is a [Backend] whose server takes pictures. A service without one answers EmbedPicture with unimplemented.
type PictureBackend interface {
	// EmbedPicture gives one [Embedding], of one picture: a JPEG or PNG, sent as it is. An error is made with [model.Refuse] and is
	// a call that failed as a whole: denied for a server that reads no pictures.
	EmbedPicture(ctx context.Context, mediaType string, data []byte) (Output, error)
}

// PictureReference is a fixed picture of a model and its vector from the model's reference library.
type PictureReference struct {
	MediaType string
	Data      []byte // sent as it is: never turned, shrunk or written again
	Vector    []float32
}

// pictureSetup completes the settings of pictures, or clears those of a driver that takes none.
func (c *Config) pictureSetup(takes bool) error {
	l := c.Limits
	if !takes {
		if len(c.PictureReference) > 0 {
			return errors.New("embed: reference pictures need a backend that takes pictures")
		}
		l.PictureBytes, l.PicturePixels, l.SendPixelsSide = 0, 0, 0
		return nil
	}
	if l.PictureBytes == 0 {
		l.PictureBytes = DefaultPictureBytes
	}
	if l.PicturePixels == 0 {
		l.PicturePixels = DefaultPicturePixels
	}
	if l.SendPixelsSide == 0 {
		l.SendPixelsSide = DefaultPictureSide
	}
	if c.PictureSimilarity == 0 {
		c.PictureSimilarity = DefaultSimilarity
	}
	switch {
	case l.SendPixelsSide < MinPictureSide:
		return fmt.Errorf("embed: send_pixels_side is at least %d", MinPictureSide)
	case !(c.PictureSimilarity > 0 && c.PictureSimilarity < 1):
		return errors.New("embed: the similarity of pictures is above 0 and below 1")
	}
	c.PictureReference = slices.Clone(c.PictureReference)
	for i, r := range c.PictureReference {
		v, ok := unit(r.Vector)
		if !slices.Contains(picture.Types(), r.MediaType) || len(r.Data) == 0 || len(r.Vector) != int(c.Model.Dimensions) || !ok {
			return fmt.Errorf("embed: reference picture %d is no JPEG or PNG, or has no vector of the model's dimensions", i)
		}
		c.PictureReference[i].Data, c.PictureReference[i].Vector = slices.Clone(r.Data), v
	}
	return nil
}

// pictureCheck is the check of the reference pictures: each is sent alone.
func (s *Service) pictureCheck() *checked {
	c := newChecked(s.c.PictureSimilarity)
	c.cannot = "embed: the picture check could not run"
	c.denied = "embed: the picture check failed: pictures are denied"
	c.once = "embed: a picture vector has another number of dimensions: only this call is denied"
	for _, r := range s.c.PictureReference {
		c.want = append(c.want, r.Vector)
	}
	c.ask = func(ctx context.Context, call *tally) (Output, string) {
		var all Output
		for _, r := range s.c.PictureReference {
			out, reason := call.see(ctx, r.MediaType, r.Data)
			if reason != "" {
				return Output{}, reason
			}
			all.Items = append(all.Items, out.Items...)
		}
		return all, ""
	}
	return c
}

// see asks the backend for one picture. It returns "" or the reason why the whole request failed.
func (t *tally) see(ctx context.Context, mediaType string, data []byte) (Output, string) {
	out, err := t.s.seeing.EmbedPicture(ctx, mediaType, data)
	if err != nil {
		reason := t.failed(ctx, err)
		// A server that no longer reads pictures is not the one that passed their check.
		if reason == ReasonDenied {
			t.s.pictures.state.lost()
		}
		return Output{}, reason
	}
	t.answered(out)
	if len(out.Items) != 1 {
		t.s.lost()
		return Output{}, ReasonKilled
	}
	return out, ""
}

// EmbedPicture takes one picture: the source, then its bytes. The source is held to the limits and the reach before any byte of
// the picture, and the picture is prepared (model/picture) before the model is asked.
func (s *Service) EmbedPicture(ctx context.Context, stream *connect.ClientStream[embedv1alpha1.EmbedPictureRequest]) (*connect.Response[embedv1alpha1.EmbedPictureResponse], error) {
	if s.seeing == nil {
		return s.UnimplementedEmbedServiceHandler.EmbedPicture(ctx, stream)
	}
	if !stream.Receive() {
		if err := model.StreamError(ctx, stream.Err()); err != nil {
			return nil, err
		}
		return nil, refuse(connect.CodeInvalidArgument, ReasonSchema, "source")
	}
	first, ok := stream.Msg().GetContent().(*embedv1alpha1.EmbedPictureRequest_Source)
	if !ok || first.Source == nil {
		return nil, refuse(connect.CodeInvalidArgument, ReasonSchema, "source")
	}
	src := first.Source
	task := &model.Task{
		Version: "embed", MaxOutputTokens: 1,
		AllowedReach: model.Reach(src.GetAllowedReach()), AllowedRegions: src.GetAllowedRegions(),
		Inputs: []model.Input{{Picture: &model.PictureInput{Size: src.GetSize(), MediaType: src.GetMediaType()}}},
	}
	res, err := model.Do(ctx, s.documents, task, pictureChunks{stream}, s.answerPicture)
	if err == nil {
		return connect.NewResponse(res), nil
	}
	reason, field := unprepared(err)
	switch {
	case reason == "":
		return nil, outwardPicture(err)
	case field != "picture":
		return nil, refuse(connect.CodeInvalidArgument, ReasonSchema, field)
	case s.texts.state.isFailed() || s.pictures.state.isFailed():
		// After a failed check every call is denied, also one of which nothing would be sent.
		return nil, refuse(connect.CodePermissionDenied, ReasonDenied, "")
	}
	return connect.NewResponse(s.pictureResponse(refused(reason), model.Usage{})), nil
}

// unprepared reads what the gate says of the picture itself, which this port says in other words: the bytes that are no good
// picture are refused in the item (field "picture", reason broken or bound), and a media type or a size that is none of a picture
// is schema. "" is every other error.
func unprepared(err error) (reason, field string) {
	var cerr *connect.Error
	if !errors.As(err, &cerr) {
		return "", ""
	}
	if _, sent := model.AttemptOf(err); sent {
		return "", ""
	}
	reason, ok := refusal.Reason(cerr)
	if !ok {
		return "", ""
	}
	switch field, _ = refusal.FieldPath(cerr); {
	case field == "picture" && reason == model.ReasonBound:
		return ReasonBound, field
	case field == "picture" && (reason == model.ReasonBroken || reason == model.ReasonKind):
		return ReasonBroken, field
	case field == "picture.media_type":
		return ReasonSchema, "source.media_type"
	case field == "picture.size" && reason == model.ReasonKind:
		return ReasonSchema, "source.size"
	}
	return "", ""
}

// pictureFields are the names the gate gives to what is a field of the source here.
var pictureFields = map[string]string{
	"allowed_reach": "source.allowed_reach", "allowed_regions": "source.allowed_regions", "picture.size": "source.size",
	"chunk": "chunk", "content": "content",
}

// outwardPicture is [outward] for a call with a picture.
func outwardPicture(err error) error {
	var cerr *connect.Error
	if !errors.As(err, &cerr) {
		return outward(err)
	}
	field, _ := refusal.FieldPath(cerr)
	return withField(err, pictureFields[field])
}

func (s *Service) pictureResponse(item *embedv1alpha1.Item, usage model.Usage) *embedv1alpha1.EmbedPictureResponse {
	return &embedv1alpha1.EmbedPictureResponse{
		Item: item, Space: s.space, Dimensions: s.c.Model.Dimensions, Engine: engineProto(s.c.Engine), Build: s.build,
		Usage: usageProto(usage),
	}
}

// answerPicture asks the model about one picture that passed the gate. Its error is made with model.Refuse. The texts are checked
// first: a server that fails their check is no server for pictures either.
func (s *Service) answerPicture(ctx context.Context, q *model.Question) (*embedv1alpha1.EmbedPictureResponse, error) {
	p := q.Parts[0].Picture
	small := min(p.Width, p.Height) < MinPictureSide
	call := &tally{s: s}
	texts, pictures := s.texts.state.awayCount(), s.pictures.state.awayCount()
	reason := ""
	item := refused(ReasonBroken)
	if !small {
		if reason = s.check(ctx, call, s.texts); reason == "" {
			reason = s.check(ctx, call, s.pictures)
		}
		if reason == "" {
			item, reason = s.see(ctx, call, p)
		}
	}
	// As in a call with texts: a server lost or found wrong while this call was at work is checked once more.
	if reason == "" && s.texts.state.doubtful(texts) {
		reason = s.check(ctx, call, s.texts)
	}
	if reason == "" && s.pictures.state.doubtful(pictures) {
		reason = s.check(ctx, call, s.pictures)
	}
	if reason != "" {
		return nil, call.refusal(reason)
	}
	res := s.pictureResponse(item, call.total())
	if len(q.Shrunk) > 0 && !small {
		sh := q.Shrunk[0]
		res.Shrunk = &embedv1alpha1.Shrunk{Width: sh.Width, Height: sh.Height, SentWidth: sh.SentWidth, SentHeight: sh.SentHeight}
	}
	return res, nil
}

// see sends one picture and makes its item. It returns the reason why the call failed, or "".
func (s *Service) see(ctx context.Context, call *tally, p *picture.Picture) (*embedv1alpha1.Item, string) {
	out, reason := call.see(ctx, p.MediaType, p.Data)
	if reason != "" {
		return nil, reason
	}
	return s.item(ctx, s.pictures, out.Items[0])
}

// pictureChunks is the rest of the stream of EmbedPicture, for model.Do.
type pictureChunks struct {
	s *connect.ClientStream[embedv1alpha1.EmbedPictureRequest]
}

func (c pictureChunks) Receive() bool { return c.s.Receive() }
func (c pictureChunks) Err() error    { return c.s.Err() }

func (c pictureChunks) Chunk() ([]byte, bool) {
	m, ok := c.s.Msg().GetContent().(*embedv1alpha1.EmbedPictureRequest_Chunk)
	if !ok {
		return nil, false
	}
	return m.Chunk, true
}
