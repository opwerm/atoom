package openai_test

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
)

// The cases make their own pictures and use no file of a third party.

func canvas(w, h int) *image.RGBA {
	m := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			m.SetRGBA(x, y, color.RGBA{uint8(x), uint8(y), 128, 255})
		}
	}
	return m
}

// jpegPicture is a JPEG of w by h as stored, with an EXIF segment that holds the orientation and the word as a camera's name, and a
// comment with the word.
func jpegPicture(w, h int, orientation uint16, word string) []byte {
	var b bytes.Buffer
	_ = jpeg.Encode(&b, canvas(w, h), nil)
	be := binary.BigEndian
	tiff := []byte("MM\x00\x2a\x00\x00\x00\x08")
	tiff = be.AppendUint16(tiff, 2) // two entries
	entry := func(tag, kind uint16, count, val uint32) {
		tiff = be.AppendUint16(tiff, tag)
		tiff = be.AppendUint16(tiff, kind)
		tiff = be.AppendUint32(tiff, count)
		tiff = be.AppendUint32(tiff, val)
	}
	entry(0x010f, 2, uint32(len(word)+1), 8+2+2*12+4) //nolint:gosec // a short word
	entry(0x0112, 3, 1, uint32(orientation)<<16)
	tiff = be.AppendUint32(tiff, 0)
	tiff = append(append(tiff, word...), 0)
	segment := func(marker byte, data []byte) []byte {
		s := []byte{0xff, marker}
		s = be.AppendUint16(s, uint16(len(data)+2)) //nolint:gosec // a short segment
		return append(s, data...)
	}
	out := []byte{0xff, 0xd8}
	out = append(out, segment(0xe1, append([]byte("Exif\x00\x00"), tiff...))...)
	out = append(out, segment(0xfe, []byte(word))...)
	out = append(out, b.Bytes()[2:]...)
	return append(out, word...) // and bytes after the end of the picture
}

func pngChunk(kind string, data []byte) []byte {
	c := binary.BigEndian.AppendUint32(nil, uint32(len(data))) //nolint:gosec // a short chunk
	c = append(append(c, kind...), data...)
	return binary.BigEndian.AppendUint32(c, crc32.ChecksumIEEE(c[4:]))
}

// pngPicture is a PNG of w by h with a text chunk that holds the word.
func pngPicture(w, h int, word string) []byte {
	var b bytes.Buffer
	_ = png.Encode(&b, canvas(w, h))
	raw := b.Bytes()
	head := 8 + 25 // the signature and IHDR
	out := append([]byte(nil), raw[:head]...)
	out = append(out, pngChunk("tEXt", []byte("Comment\x00"+word))...)
	out = append(out, raw[head:]...)
	return append(out, word...)
}

// hugePNG is a few bytes that claim to be 100,000 by 100,000 pixels.
func hugePNG() []byte {
	ihdr := binary.BigEndian.AppendUint32(nil, 100_000)
	ihdr = binary.BigEndian.AppendUint32(ihdr, 100_000)
	ihdr = append(ihdr, 8, 2, 0, 0, 0)
	out := []byte("\x89PNG\r\n\x1a\n")
	out = append(out, pngChunk("IHDR", ihdr)...)
	out = append(out, pngChunk("IDAT", []byte{0x78, 0x9c, 0x03, 0x00, 0x00, 0x00, 0x00, 0x01})...)
	return append(out, pngChunk("IEND", nil)...)
}

// size is the media type and the size of a picture the service got.
func size(data []byte) (string, int, int) {
	c, kind, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return "", 0, 0
	}
	return "image/" + kind, c.Width, c.Height
}
