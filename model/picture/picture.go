// Package picture makes a picture of an unknown sender fit to be given to a model (record 0069). A driver of the model port calls
// [Prepare] for every picture of a task.
//
// It takes JPEG and PNG and nothing else. It reads the size from the header and refuses too many pixels before it decodes. It then
// decodes, turns the picture upright by its EXIF orientation, shrinks it if it is larger than the side the caller names, and writes
// it again. Nothing of the old file is passed on but the pixels: no place, camera or time, no thumbnail, no comment, no bytes after
// the end of the picture, and no colour profile (a picture in a wide colour space can look a little different). A picture is never
// enlarged. The orientation is applied first, so dropping the metadata does not turn the picture.
//
// Memory is bounded by the limits of [Rules]: the input bytes, about 4 to 16 bytes a pixel while it decodes, and the shrunk copy.
// Time is bounded by the pixels and by [MaxScans], because a small progressive JPEG with very many scans takes very long to decode.
package picture

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
)

// The media types this package takes.
const (
	JPEG = "image/jpeg"
	PNG  = "image/png"
)

// Types are the media types [Prepare] takes.
func Types() []string { return []string{JPEG, PNG} }

// MaxScans is the most scans a JPEG may have. libjpeg-turbo writes 6 (grey), 10 (colour) or 14 (RGB) scans and, by its script,
// 18 for four components; mozjpeg, which picks its own, gave 6 to 14. The count is of every start-of-scan marker in the bytes, so
// a thumbnail or a second picture in the same file counts too.
//
// A picture within the limit can still take long: a progressive JPEG of 52 million pixels with 20 scans took about 3.5 to 4.5
// seconds on one core of a desktop processor of 2025, against about 2.6 for a baseline one. Decoding cannot be cancelled.
const MaxScans = 20

// quality is the JPEG quality of the picture that is written again.
const quality = 92

// minSide is the smallest longer side [Rules.SentBytes] may shrink a picture to.
const minSide = 64

// The errors of [Prepare]. They hold nothing of the picture.
var (
	ErrKind   = errors.New("picture: not a JPEG or PNG")
	ErrBroken = errors.New("picture: cannot be decoded")
	ErrBound  = errors.New("picture: over a limit")
)

// Rules are the limits of one picture.
type Rules struct {
	Bytes  uint64 // the most bytes of the picture as it comes; required
	Pixels uint64 // the most width times height of the picture as it comes; required
	Side   uint32 // the longer side it is shrunk to; 0 keeps the size
	// SentBytes is the most bytes of the picture that is written; 0 is no limit. A picture that is over it is shrunk further.
	SentBytes uint64
}

// Picture is a picture ready to leave the driver.
type Picture struct {
	Data      []byte
	MediaType string // of Data
	// Width and Height are those of the upright picture as it came; SentWidth and SentHeight those of Data.
	Width, Height         uint32
	SentWidth, SentHeight uint32
}

// Shrunk says that the picture was made smaller.
func (p Picture) Shrunk() bool { return p.SentWidth != p.Width || p.SentHeight != p.Height }

// Prepare checks, decodes, turns, shrinks and writes one picture. mediaType is what the sender believes it is; the bytes decide
// which decoder reads it. It returns [ErrKind], [ErrBroken], [ErrBound] or the error of ctx.
func Prepare(ctx context.Context, data []byte, mediaType string, r Rules) (out Picture, err error) {
	// A decoder that panics on a hostile file must not take the driver down.
	defer func() {
		if recover() != nil {
			out, err = Picture{}, ErrBroken
		}
	}()
	src, kind, orientation, err := decodeChecked(ctx, data, mediaType, r)
	if err != nil {
		return Picture{}, err
	}
	up := upright(src, orientation)
	side := int(r.Side)
	for {
		w, h := fit(up.w, up.h, side)
		dst, err := resample(ctx, up, w, h, kind)
		if err != nil {
			return Picture{}, err
		}
		var b bytes.Buffer
		if kind == JPEG {
			err = jpeg.Encode(&b, dst, &jpeg.Options{Quality: quality})
		} else {
			err = png.Encode(&b, dst)
		}
		if err != nil {
			return Picture{}, fmt.Errorf("picture: write: %w", err)
		}
		if r.SentBytes == 0 || uint64(b.Len()) <= r.SentBytes { //nolint:gosec // a length
			return Picture{
				Data: b.Bytes(), MediaType: kind,
				Width: uint32(up.w), Height: uint32(up.h), //nolint:gosec // below Pixels
				SentWidth: uint32(w), SentHeight: uint32(h), //nolint:gosec // at most the above
			}, nil
		}
		side = max(w, h) * 4 / 5
		if side < minSide {
			return Picture{}, ErrBound
		}
	}
}

// Upright decodes a picture for a driver that works on its pixels, such as one that cuts it into pieces: the checks and limits of
// [Prepare] (Bytes and Pixels of r), turned by its EXIF orientation, with no shrinking and nothing written again. Transparency is
// dropped, not blended: a pixel keeps the colour it holds, as the usual conversion to RGB does. kind is the media type that the
// bytes are.
func Upright(ctx context.Context, data []byte, mediaType string, r Rules) (out *image.RGBA, kind string, err error) {
	defer func() {
		if recover() != nil {
			out, kind, err = nil, "", ErrBroken
		}
	}()
	src, kind, orientation, err := decodeChecked(ctx, data, mediaType, r)
	if err != nil {
		return nil, "", err
	}
	out, err = opaque(ctx, upright(src, orientation))
	if err != nil {
		return nil, "", err
	}
	return out, kind, nil
}

// decodeChecked holds a picture to its kind and its limits and decodes it as it is stored.
func decodeChecked(ctx context.Context, data []byte, mediaType string, r Rules) (image.RGBA64Image, string, int, error) {
	fail := func(err error) (image.RGBA64Image, string, int, error) { return nil, "", 0, err }
	if mediaType != JPEG && mediaType != PNG {
		return fail(ErrKind)
	}
	if uint64(len(data)) > r.Bytes {
		return fail(ErrBound)
	}
	var (
		kind        string
		config      func(io.Reader) (image.Config, error)
		decode      func(io.Reader) (image.Image, error)
		orientation int
	)
	switch {
	case bytes.HasPrefix(data, []byte{0xff, 0xd8, 0xff}):
		kind, config, decode, orientation = JPEG, jpeg.DecodeConfig, jpeg.Decode, jpegOrientation(data)
		// Every scan starts with these two bytes, so their number is at least the number of scans.
		if bytes.Count(data, []byte{0xff, 0xda}) > MaxScans {
			return fail(ErrBound)
		}
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		kind, config, decode, orientation = PNG, png.DecodeConfig, png.Decode, pngOrientation(data)
	default:
		return fail(ErrKind)
	}
	c, err := config(bytes.NewReader(data))
	if err != nil || c.Width <= 0 || c.Height <= 0 {
		return fail(ErrBroken)
	}
	if uint64(c.Width) > r.Pixels/uint64(c.Height) {
		return fail(ErrBound)
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	img, err := decode(bytes.NewReader(data))
	if err != nil {
		return fail(ErrBroken)
	}
	src, ok := img.(image.RGBA64Image)
	if !ok {
		return fail(ErrBroken)
	}
	return src, kind, orientation, nil
}

// fit is the size of a picture of w by h whose longer side may be side; 0 keeps it.
func fit(w, h, side int) (int, int) {
	long := max(w, h)
	if side <= 0 || long <= side {
		return w, h
	}
	scale := func(n int) int { return max(1, int((int64(n)*int64(side)+int64(long)/2)/int64(long))) }
	return scale(w), scale(h)
}
