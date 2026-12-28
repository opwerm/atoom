package openai_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"image"
	"image/png"
	"log/slog"
	"math"
	"strings"
	"testing"
	"time"

	"atoom.id/embed"
	"atoom.id/embed/conformance"
	embedv1alpha1 "atoom.id/embed/gen/atoom/embed/v1alpha1"
	"atoom.id/embed/openai"
	"atoom.id/model/modeltest"
)

// cardPicture is the reference picture of the tests: the port sends it as it is, so it need not be a picture at all.
const cardPicture = "the bytes of a fixed picture"

// pictured adds to a card a reference picture whose vector is the stand-in's.
func pictured(c map[string]any) {
	v := reference(cardPicture)
	c["pictures"] = []any{map[string]any{
		"name": "n", "media_type": "image/png", "data": base64.StdEncoding.EncodeToString([]byte(cardPicture)), "vector": v["vector"],
	}}
}

func seeingOptions(address, card string) openai.Options {
	o := options(address, card)
	o.Pictures, o.PictureTokens = openai.PicturesLlamaCpp, 280
	return o
}

func picturePNG(t *testing.T) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewGray(image.Rect(0, 0, 32, 32))); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func sendPicture(t *testing.T, c conformance.Client, data []byte) (*embedv1alpha1.EmbedPictureResponse, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	return embed.SendPicture(ctx, c, &embedv1alpha1.Source{
		Size: uint64(len(data)), MediaType: "image/png", AllowedReach: embedv1alpha1.Reach_REACH_MACHINE,
	}, bytes.NewReader(data))
}

// The reference picture of the card goes to the server as the card has it; a server that is started again is checked again; one
// with no picture file is denied for pictures and works for texts.
func TestPictures(t *testing.T) {
	s := newStand(t, 0)
	_, c := driver(t, seeingOptions(s.url, cardOf(t, pictured)))
	caps := capabilities(t, c)
	if l := caps.GetLimits(); len(caps.GetPictureTypes()) != 2 || l.GetSendPixelsSide() != 1024 || s.stand.Asked() != 0 {
		t.Errorf("%v", caps)
	}
	res, err := sendPicture(t, c, picturePNG(t))
	if err != nil || res.GetItem().GetVector() == nil {
		t.Fatal(res, err)
	}
	var shapes []string
	var first []byte
	for _, r := range s.stand.Since(0) {
		shapes = append(shapes, r.Shape)
		if r.Shape == "picture" && first == nil {
			first = r.Parts[0].Data
		}
	}
	if strings.Join(shapes, " ") != "embeddings picture picture" || string(first) != cardPicture {
		t.Errorf("%v, %q", shapes, first)
	}
	if res.GetUsage() == nil || res.GetUsage().InputTokens != nil {
		t.Errorf("the tokens of a picture are not known: %v", res.GetUsage())
	}

	s.stand.Restart()
	n := s.stand.Count()
	if _, err := sendPicture(t, c, picturePNG(t)); err != nil {
		t.Fatal(err)
	}
	// The old marker fails, the new one works, and then both checks run again.
	if got := s.stand.Count() - n; got != 4 {
		t.Errorf("%d requests after a restart", got)
	}
	if got := capabilities(t, c).GetPictureCheck(); got != embedv1alpha1.SpaceCheck_SPACE_CHECK_CHECKED {
		t.Errorf("%v", got)
	}

	s.stand.Restart()
	s.stand.NoVision = true
	if _, err := sendPicture(t, c, picturePNG(t)); reasonOf(err) != embed.ReasonDenied {
		t.Errorf("%v", err)
	}
	if _, err := call(t, c, "a text"); err != nil {
		t.Errorf("a text: %v", err)
	}
}

// A picture_similarity of the card is the threshold of the picture check, and of nothing else.
func TestThePictureSimilarity(t *testing.T) {
	off := func(similarity float64) func(map[string]any) {
		return func(c map[string]any) {
			pictured(c)
			v, other := modeltest.Vector(cardPicture), modeltest.Vector("another")
			var b []byte
			for i := range v {
				b = binary.LittleEndian.AppendUint32(b, math.Float32bits(v[i]+0.1*other[i]))
			}
			c["pictures"].([]any)[0].(map[string]any)["vector"] = base64.StdEncoding.EncodeToString(b)
			c["picture_similarity"] = similarity
		}
	}
	for similarity, want := range map[float64]string{0.99: "", 0.999: embed.ReasonDenied} {
		s := newStand(t, 0)
		_, c := driver(t, seeingOptions(s.url, cardOf(t, off(similarity))))
		if _, err := sendPicture(t, c, picturePNG(t)); reasonOf(err) != want {
			t.Errorf("similarity %g: %v", similarity, err)
		}
		if _, err := call(t, c, "a text"); err != nil {
			t.Errorf("a text: %v", err)
		}
	}
}

// The built-in cards have no reference picture yet: the picture check stays unchecked.
func TestTheBuiltInCardsHaveNoPictures(t *testing.T) {
	for _, name := range openai.Cards() {
		s := newStand(t, 0)
		o := seeingOptions(s.url, "")
		o.Card = name
		_, c := driver(t, o)
		if got := capabilities(t, c).GetPictureCheck(); got != embedv1alpha1.SpaceCheck_SPACE_CHECK_UNCHECKED {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func TestBadPictureSettings(t *testing.T) {
	for name, change := range map[string]func(*openai.Options){
		"another form": func(o *openai.Options) { o.Pictures = "openai" },
		"no tokens":    func(o *openai.Options) { o.PictureTokens = 0 },
		"tokens alone": func(o *openai.Options) { o.Pictures = "" },
	} {
		o := seeingOptions("http://127.0.0.1:1", cardOf(t, nil))
		change(&o)
		if _, err := openai.New(o); err == nil {
			t.Errorf("%s: taken", name)
		}
	}
	entry := func(change func(map[string]any)) string {
		return cardOf(t, func(c map[string]any) {
			pictured(c)
			change(c["pictures"].([]any)[0].(map[string]any))
		})
	}
	for name, path := range map[string]string{
		"unknown member":       entry(func(p map[string]any) { p["text"] = "t" }),
		"a name in other case": entry(func(p map[string]any) { p["Data"] = "AAAA" }),
		"another type":         entry(func(p map[string]any) { p["media_type"] = "image/gif" }),
		"no data":              entry(func(p map[string]any) { p["data"] = "" }),
		"not base64":           entry(func(p map[string]any) { p["data"] = "!" }),
		"short vector":         entry(func(p map[string]any) { p["vector"] = "AAAAAA==" }),
		"similarity 1":         cardOf(t, func(c map[string]any) { c["picture_similarity"] = 1 }),
		"a null picture":       cardOf(t, func(c map[string]any) { c["pictures"] = []any{nil} }),
	} {
		if _, err := openai.New(options("http://127.0.0.1:1", path)); err == nil || !strings.HasPrefix(err.Error(), "openai: the card") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// With pictures the build changes with their form, the tokens and the side; the space never does.
func TestTheBuildOfADriverWithPictures(t *testing.T) {
	get := func(change func(*openai.Options)) (string, string) {
		o := seeingOptions("http://127.0.0.1:1", "")
		o.Client.Logger = slog.New(slog.DiscardHandler)
		change(&o)
		_, c := driver(t, o)
		caps := capabilities(t, c)
		return caps.GetBuild(), caps.GetSpace()
	}
	build, space := get(func(*openai.Options) {})
	without, plain := get(func(o *openai.Options) { o.Pictures, o.PictureTokens = "", 0 })
	if build == without || space != plain || space != bgeM3Space {
		t.Errorf("build %s and %s, space %s and %s", build, without, space, plain)
	}
	said, _ := get(func(o *openai.Options) {
		o.Limits = embed.DefaultLimits()
		o.Limits.SendPixelsSide = embed.DefaultPictureSide
	})
	if said != build {
		t.Error("the default side, said, changes the build")
	}
	for name, change := range map[string]func(*openai.Options){
		"tokens": func(o *openai.Options) { o.PictureTokens = 560 },
		"side": func(o *openai.Options) {
			o.Limits = embed.DefaultLimits()
			o.Limits.SendPixelsSide = 512
		},
	} {
		if b, s := get(change); b == build || s != space {
			t.Errorf("%s: build %s was %s", name, b, build)
		}
	}
}
