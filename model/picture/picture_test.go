package picture

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math/rand/v2"
	"testing"
)

var rules = Rules{Bytes: 1 << 20, Pixels: 1 << 20}

func encodePNG(t *testing.T, m image.Image) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, m); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func chunk(kind string, data []byte) []byte {
	c := binary.BigEndian.AppendUint32(nil, uint32(len(data))) //nolint:gosec // short
	c = append(append(c, kind...), data...)
	return binary.BigEndian.AppendUint32(c, crc32.ChecksumIEEE(c[4:]))
}

// withOrientation puts an eXIf chunk after IHDR, little endian.
func withOrientation(p []byte, o uint16) []byte {
	tiff := []byte("II\x2a\x00\x08\x00\x00\x00\x01\x00")
	tiff = binary.LittleEndian.AppendUint16(tiff, 0x0112)
	tiff = binary.LittleEndian.AppendUint16(tiff, 3)
	tiff = binary.LittleEndian.AppendUint32(tiff, 1)
	tiff = binary.LittleEndian.AppendUint32(tiff, uint32(o))
	tiff = append(tiff, 0, 0, 0, 0)
	out := append([]byte(nil), p[:33]...)
	return append(append(out, chunk("eXIf", tiff)...), p[33:]...)
}

func decode(t *testing.T, b []byte) image.Image {
	t.Helper()
	m, _, err := image.Decode(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// Each orientation shows the stored 2 by 3 picture as the EXIF standard says.
func TestOrientation(t *testing.T) {
	stored := image.NewGray(image.Rect(0, 0, 3, 2))
	copy(stored.Pix, []byte{10, 20, 30, 40, 50, 60}) // rows: 10 20 30 / 40 50 60
	for o, want := range map[uint16]struct {
		w, h int
		pix  []byte
	}{
		1: {3, 2, []byte{10, 20, 30, 40, 50, 60}},
		2: {3, 2, []byte{30, 20, 10, 60, 50, 40}},
		3: {3, 2, []byte{60, 50, 40, 30, 20, 10}},
		4: {3, 2, []byte{40, 50, 60, 10, 20, 30}},
		5: {2, 3, []byte{10, 40, 20, 50, 30, 60}},
		6: {2, 3, []byte{40, 10, 50, 20, 60, 30}},
		7: {2, 3, []byte{60, 30, 50, 20, 40, 10}},
		8: {2, 3, []byte{30, 60, 20, 50, 10, 40}},
	} {
		out, err := Prepare(t.Context(), withOrientation(encodePNG(t, stored), o), PNG, rules)
		if err != nil {
			t.Fatal(err)
		}
		g, ok := decode(t, out.Data).(*image.Gray)
		if !ok || g.Rect.Dx() != want.w || g.Rect.Dy() != want.h || !bytes.Equal(g.Pix, want.pix) {
			t.Errorf("orientation %d: %v %v", o, g.Rect, g.Pix)
		}
		if bytes.Contains(out.Data, []byte("eXIf")) || out.Shrunk() {
			t.Errorf("orientation %d: metadata or shrunk", o)
		}
	}
}

func TestShrinkingIsTheMeanOfTheArea(t *testing.T) {
	m := image.NewGray(image.Rect(0, 0, 4, 2))
	copy(m.Pix, []byte{0, 200, 100, 100, 0, 200, 100, 100})
	out, err := Prepare(t.Context(), encodePNG(t, m), PNG, Rules{Bytes: 1 << 20, Pixels: 100, Side: 2})
	if err != nil {
		t.Fatal(err)
	}
	g := decode(t, out.Data).(*image.Gray)
	if !bytes.Equal(g.Pix, []byte{100, 100}) || out.Width != 4 || out.SentWidth != 2 || out.SentHeight != 1 || !out.Shrunk() {
		t.Fatalf("%v %+v", g.Pix, out)
	}
	// 3 pixels into 2: each result covers one pixel and a half.
	n := image.NewGray(image.Rect(0, 0, 3, 1))
	copy(n.Pix, []byte{0, 90, 240})
	out, err = Prepare(t.Context(), encodePNG(t, n), PNG, Rules{Bytes: 1 << 20, Pixels: 100, Side: 2})
	if err != nil {
		t.Fatal(err)
	}
	if g := decode(t, out.Data).(*image.Gray); !bytes.Equal(g.Pix, []byte{30, 190}) {
		t.Fatalf("%v", g.Pix)
	}
}

// A driver that cuts a page works in the coordinates of the upright picture, on the colours as they are stored: a blend or a
// premultiplied colour would turn a transparent background black.
func TestUprightTurnsAndKeepsTheStoredColour(t *testing.T) {
	m := image.NewNRGBA(image.Rect(0, 0, 3, 2))
	m.SetNRGBA(0, 0, color.NRGBA{200, 100, 50, 0})
	m.SetNRGBA(2, 1, color.NRGBA{10, 20, 30, 128})
	out, kind, err := Upright(t.Context(), withOrientation(encodePNG(t, m), 6), PNG, rules)
	if err != nil || kind != PNG || out.Rect.Dx() != 2 || out.Rect.Dy() != 3 {
		t.Fatalf("%v %q %v", out, kind, err)
	}
	// A quarter turn clockwise: the top left goes to the top right, the bottom right to the bottom left.
	if a, b := out.RGBAAt(1, 0), out.RGBAAt(0, 2); a != (color.RGBA{200, 100, 50, 255}) || b != (color.RGBA{10, 20, 30, 255}) {
		t.Errorf("%v %v", a, b)
	}
}

func TestTransparencyIsKept(t *testing.T) {
	m := image.NewNRGBA(image.Rect(0, 0, 2, 1))
	m.SetNRGBA(0, 0, color.NRGBA{200, 100, 50, 128})
	out, err := Prepare(t.Context(), encodePNG(t, m), PNG, rules)
	if err != nil {
		t.Fatal(err)
	}
	got := color.NRGBAModel.Convert(decode(t, out.Data).At(0, 0)).(color.NRGBA)
	if got.A != 128 || got.R < 198 || got.R > 201 || got.B < 48 || got.B > 51 {
		t.Fatalf("%v", got)
	}
}

func TestLimitsAndHostileFiles(t *testing.T) {
	var j bytes.Buffer
	if err := jpeg.Encode(&j, image.NewRGBA(image.Rect(0, 0, 64, 64)), nil); err != nil {
		t.Fatal(err)
	}
	good := j.Bytes()
	manyScans := append(bytes.Clone(good), bytes.Repeat([]byte{0xff, 0xda}, MaxScans)...)
	huge := []byte("\x89PNG\r\n\x1a\n")
	ihdr := binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, 100_000), 100_000)
	huge = append(huge, chunk("IHDR", append(ihdr, 8, 6, 0, 0, 0))...)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for name, c := range map[string]struct {
		ctx  context.Context
		data []byte
		kind string
		r    Rules
		want error
	}{
		"good":           {t.Context(), good, JPEG, rules, nil},
		"the most scans": {t.Context(), manyScans[:len(manyScans)-2], JPEG, rules, nil},
		"believed a PNG": {t.Context(), good, PNG, rules, nil},
		"over bytes":     {t.Context(), good, JPEG, Rules{Bytes: 10, Pixels: 1 << 20}, ErrBound},
		"over pixels":    {t.Context(), good, JPEG, Rules{Bytes: 1 << 20, Pixels: 64*64 - 1}, ErrBound},
		"huge header":    {t.Context(), huge, PNG, rules, ErrBound},
		"many scans":     {t.Context(), manyScans, JPEG, rules, ErrBound},
		"cut short":      {t.Context(), good[:len(good)/2], JPEG, rules, ErrBroken},
		"nothing":        {t.Context(), nil, JPEG, rules, ErrKind},
		"a GIF":          {t.Context(), []byte("GIF89a"), PNG, rules, ErrKind},
		"another type":   {t.Context(), good, "image/webp", rules, ErrKind},
		"gone":           {ctx, good, JPEG, rules, context.Canceled},
		"cannot be sent": {t.Context(), good, JPEG, Rules{Bytes: 1 << 20, Pixels: 1 << 20, SentBytes: 10}, ErrBound},
	} {
		if _, err := Prepare(c.ctx, c.data, c.kind, c.r); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
}

func TestShrunkUntilItFitsTheBytes(t *testing.T) {
	m := image.NewGray(image.Rect(0, 0, 400, 400))
	for i := range m.Pix {
		m.Pix[i] = uint8(rand.Uint32()) //nolint:gosec // noise
	}
	out, err := Prepare(t.Context(), encodePNG(t, m), PNG, Rules{Bytes: 1 << 20, Pixels: 1 << 20, SentBytes: 20_000})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Data) > 20_000 || !out.Shrunk() {
		t.Fatalf("%d bytes, %+v", len(out.Data), out.SentWidth)
	}
}
