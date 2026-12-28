package embed_test

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/embed"
	"atoom.id/embed/conformance"
	embedv1alpha1 "atoom.id/embed/gen/atoom/embed/v1alpha1"
	"atoom.id/model"
)

// sees is the test server that also takes pictures.
type sees struct {
	*server
	pictures [][]byte // what it got, in order
	see      func(data []byte) (embed.Output, error)
}

func (s *sees) EmbedPicture(_ context.Context, _ string, data []byte) (embed.Output, error) {
	s.pictures = append(s.pictures, slices.Clone(data))
	if s.see != nil {
		return s.see(data)
	}
	return one(1, 0), nil
}

func one(v ...float32) embed.Output { return embed.Output{Items: []embed.Embedding{{Vector: v}}} }

func pngOf(w, h int) []byte {
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewGray(image.Rect(0, 0, w, h))); err != nil {
		panic(err)
	}
	return b.Bytes()
}

var reference = []byte("\x89PNG\r\n\x1a\nnot decoded by the port")

// seeingService has a reference text and a reference picture, and both pass.
func seeingService(t *testing.T, b *sees, logs *bytes.Buffer) (*embed.Service, conformance.Client) {
	t.Helper()
	c := config(b, logs)
	c.PictureReference = []embed.PictureReference{{MediaType: "image/png", Data: reference, Vector: []float32{1, 0}}}
	s := service(t, c)
	client, stop := conformance.InProcess(s.Handler())
	t.Cleanup(stop)
	return s, client
}

func sendPicture(t *testing.T, c conformance.Client, data []byte) (*embedv1alpha1.EmbedPictureResponse, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	return embed.SendPicture(ctx, c, &embedv1alpha1.Source{
		Size: uint64(len(data)), MediaType: "image/png", AllowedReach: embedv1alpha1.Reach_REACH_MACHINE,
	}, bytes.NewReader(data))
}

func pictureCheck(t *testing.T, c conformance.Client) embedv1alpha1.SpaceCheck {
	t.Helper()
	res, err := c.Capabilities(t.Context(), connect.NewRequest(&embedv1alpha1.CapabilitiesRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	return res.Msg.GetPictureCheck()
}

// newSees answers texts with the first vector of the space, which its reference texts have.
func newSees() *sees {
	s := &server{}
	s.set(gives(1, 0))
	return &sees{server: s}
}

// A backend that takes no pictures has none of the limits and the check of them, and answers unimplemented.
func TestABackendWithNoPictures(t *testing.T) {
	var logs bytes.Buffer
	b := &server{}
	b.set(gives(1, 0))
	l := embed.DefaultLimits()
	l.PictureBytes = 100
	c := config(b, &logs)
	c.Limits = l
	client, stop := conformance.InProcess(service(t, c).Handler())
	t.Cleanup(stop)
	res, err := client.Capabilities(t.Context(), connect.NewRequest(&embedv1alpha1.CapabilitiesRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if m := res.Msg; len(m.GetPictureTypes()) != 0 || m.GetPictureCheck() != 0 || m.GetLimits().GetPictureBytes() != 0 {
		t.Errorf("%v", m)
	}
	if _, err := sendPicture(t, client, pngOf(20, 20)); connect.CodeOf(err) != connect.CodeUnimplemented {
		t.Errorf("%v", err)
	}
}

// The reference pictures are sent as they are, after the reference texts, and once; a picture of a call is written again.
func TestThePictureCheck(t *testing.T) {
	var logs bytes.Buffer
	b := newSees()
	_, c := seeingService(t, b, &logs)
	if got := pictureCheck(t, c); got != embedv1alpha1.SpaceCheck_SPACE_CHECK_UNCHECKED {
		t.Errorf("%v", got)
	}
	sent := pngOf(2048, 100)
	for range 2 {
		res, err := sendPicture(t, c, sent)
		if err != nil {
			t.Fatal(err)
		}
		s := res.GetShrunk()
		if res.GetItem().GetVector() == nil || s.GetWidth() != 2048 || s.GetSentWidth() != 1024 || s.GetSentHeight() != 50 {
			t.Errorf("%v", res)
		}
	}
	if len(b.pictures) != 3 || !bytes.Equal(b.pictures[0], reference) || bytes.Equal(b.pictures[1], sent) {
		t.Errorf("%d pictures sent", len(b.pictures))
	}
	if got := pictureCheck(t, c); got != embedv1alpha1.SpaceCheck_SPACE_CHECK_CHECKED {
		t.Errorf("%v", got)
	}
}

// A picture that is very small is refused with nothing sent of it.
func TestAVerySmallPicture(t *testing.T) {
	var logs bytes.Buffer
	b := newSees()
	_, c := seeingService(t, b, &logs)
	res, err := sendPicture(t, c, pngOf(4000, embed.MinPictureSide-1))
	if err != nil || res.GetItem().GetRefused() != embed.ReasonBroken || res.GetShrunk() != nil || len(b.pictures) != 0 {
		t.Errorf("%v %v, %d pictures", res, err, len(b.pictures))
	}
}

// A failed picture check denies pictures and leaves the texts; a failed check of the texts denies both.
func TestWhatAFailedCheckDenies(t *testing.T) {
	var logs bytes.Buffer
	b := newSees()
	b.see = func([]byte) (embed.Output, error) { return one(0, 1), nil }
	s, c := seeingService(t, b, &logs)
	for range 2 {
		_, err := sendPicture(t, c, pngOf(20, 20))
		want(t, "a picture", err, embed.ReasonDenied, true)
		if _, err := documents(t, s, "a text"); err != nil {
			t.Errorf("a text: %v", err)
		}
	}
	if got := pictureCheck(t, c); got != embedv1alpha1.SpaceCheck_SPACE_CHECK_FAILED || check(s) != embedv1alpha1.SpaceCheck_SPACE_CHECK_CHECKED {
		t.Errorf("%v, %v", got, check(s))
	}
	if !strings.Contains(logs.String(), "picture check failed") {
		t.Errorf("log: %s", logs.String())
	}

	b = newSees()
	b.set(gives(0, 1))
	s, c = seeingService(t, b, &logs)
	_, err := sendPicture(t, c, pngOf(20, 20))
	want(t, "a picture after the texts failed", err, embed.ReasonDenied, true)
	if len(b.pictures) != 0 || check(s) != embedv1alpha1.SpaceCheck_SPACE_CHECK_FAILED {
		t.Errorf("%d pictures, %v", len(b.pictures), check(s))
	}
}

// A server that is started again runs both checks again before the call is answered, and one that reads no pictures any more is
// no longer checked.
func TestAServerStartedAgain(t *testing.T) {
	var logs bytes.Buffer
	b := newSees()
	s, c := seeingService(t, b, &logs)
	if _, err := sendPicture(t, c, pngOf(20, 20)); err != nil {
		t.Fatal(err)
	}
	restarted := true
	b.see = func([]byte) (embed.Output, error) {
		out := one(1, 0)
		out.Restarted, restarted = restarted, false
		return out, nil
	}
	texts, pictures := len(b.calls()), len(b.pictures)
	if _, err := sendPicture(t, c, pngOf(20, 20)); err != nil {
		t.Fatal(err)
	}
	if len(b.calls()) != texts+1 || len(b.pictures) != pictures+2 {
		t.Errorf("%d texts and %d pictures: both checks run again", len(b.calls())-texts, len(b.pictures)-pictures)
	}

	b.see = func([]byte) (embed.Output, error) { return embed.Output{}, model.Refuse(model.ReasonDenied, nil) }
	_, err := sendPicture(t, c, pngOf(20, 20))
	want(t, "a server with no pictures", err, embed.ReasonDenied, false)
	if got := pictureCheck(t, c); got != embedv1alpha1.SpaceCheck_SPACE_CHECK_UNCHECKED || check(s) != embedv1alpha1.SpaceCheck_SPACE_CHECK_CHECKED {
		t.Errorf("%v, %v", got, check(s))
	}
}

func TestSettingsOfPicturesThatNoDriverMayStartWith(t *testing.T) {
	var logs bytes.Buffer
	good := embed.PictureReference{MediaType: "image/png", Data: reference, Vector: []float32{1, 0}}
	for name, change := range map[string]func(*embed.Config){
		"a side too small": func(c *embed.Config) { c.Limits = embed.DefaultLimits(); c.Limits.SendPixelsSide = 8 },
		"similarity":       func(c *embed.Config) { c.PictureSimilarity = 1 },
		"no data":          func(c *embed.Config) { r := good; r.Data = nil; c.PictureReference = []embed.PictureReference{r} },
		"another type": func(c *embed.Config) {
			r := good
			r.MediaType = "image/gif"
			c.PictureReference = []embed.PictureReference{r}
		},
		"a short vector": func(c *embed.Config) {
			r := good
			r.Vector = r.Vector[:1]
			c.PictureReference = []embed.PictureReference{r}
		},
		"references with no pictures": func(c *embed.Config) {
			c.Backend, c.PictureReference = &server{}, []embed.PictureReference{good}
		},
	} {
		c := config(newSees(), &logs)
		change(&c)
		if _, err := embed.New(c); err == nil {
			t.Errorf("%s: taken", name)
		}
	}
}
