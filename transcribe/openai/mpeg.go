package openai

// The ID3v2 tags in front of an MP3, Ogg or FLAC file are taken off, with zeros that pad them, and what follows must have the
// structure of the kind: for MP3 two frames that follow one another. A tag is room for any bytes, and a converter that skips it
// reads what is behind it as whatever it looks like, a playlist of other files included.

// maxPadding is the most bytes of zeros, in all, that some taggers leave after a tag, beyond the length it says.
const maxPadding = 64 << 10

// untagged returns the file behind its ID3v2 tags and their padding, the file itself when it has none; false when a tag is
// malformed or longer than the file, or the padding is longer than maxPadding.
func untagged(b []byte) ([]byte, bool) {
	padding := 0
	for len(b) >= 10 && string(b[:3]) == "ID3" {
		n, ok := tagLength(b)
		if !ok || n > len(b) {
			return nil, false
		}
		b = b[n:]
		for len(b) > 0 && b[0] == 0 && padding <= maxPadding {
			b, padding = b[1:], padding+1
		}
		if padding > maxPadding {
			return nil, false
		}
	}
	return b, true
}

// mpegFrames returns the file from its first frame on; false when no two frames follow the tags and their padding.
func mpegFrames(b []byte) ([]byte, bool) {
	b, ok := untagged(b)
	if !ok {
		return nil, false
	}
	first, ok := frameAt(b)
	if !ok || first.length > len(b) {
		return nil, false
	}
	second, ok := frameAt(b[first.length:])
	if !ok || second.stream != first.stream {
		return nil, false
	}
	return b, true
}

// tagLength is the length of the ID3v2 tag at the start of b, its header and its footer included.
func tagLength(b []byte) (int, bool) {
	if b[3] == 0xff || b[4] == 0xff || b[6]|b[7]|b[8]|b[9] >= 0x80 {
		return 0, false
	}
	n := 10 + (int(b[6])<<21 | int(b[7])<<14 | int(b[8])<<7 | int(b[9]))
	if b[5]&0x10 != 0 {
		n += 10
	}
	return n, true
}

// mpegFrame is what a frame header says (ISO 11172-3 and 13818-3).
type mpegFrame struct {
	length int
	// stream is what every frame of one stream has alike: the version, the layer and the sample rate.
	stream [2]byte
}

// kbit are the bit rates of the indices 1 to 14, by version and layer.
var kbit = map[[2]bool][3][14]int{
	// MPEG-1: layer I, II, III.
	{true}: {
		{32, 64, 96, 128, 160, 192, 224, 256, 288, 320, 352, 384, 416, 448},
		{32, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 384},
		{32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320},
	},
	// MPEG-2 and 2.5.
	{false}: {
		{32, 48, 56, 64, 80, 96, 112, 128, 144, 160, 176, 192, 224, 256},
		{8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160},
		{8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160},
	},
}

// frameAt reads the frame header at the start of b. A free bit rate is not taken: its length is in no header.
func frameAt(b []byte) (mpegFrame, bool) {
	if len(b) < 4 || b[0] != 0xff || b[1]&0xe0 != 0xe0 {
		return mpegFrame{}, false
	}
	version, layer := b[1]>>3&3, 4-int(b[1]>>1&3) // version 3 is MPEG-1, 2 is MPEG-2, 0 is MPEG-2.5
	rate, sampling, padding := int(b[2]>>4), int(b[2]>>2&3), int(b[2]>>1&1)
	if version == 1 || layer == 4 || rate == 0 || rate == 15 || sampling == 3 {
		return mpegFrame{}, false
	}
	hz := [3]int{44100, 48000, 32000}[sampling]
	switch version {
	case 2:
		hz /= 2
	case 0:
		hz /= 4
	}
	bits := kbit[[2]bool{version == 3}][layer-1][rate-1] * 1000
	var n int
	switch {
	case layer == 1:
		n = (12*bits/hz + padding) * 4
	case layer == 3 && version != 3:
		n = 72*bits/hz + padding
	default:
		n = 144*bits/hz + padding
	}
	return mpegFrame{length: n, stream: [2]byte{b[1] & 0x1e, byte(sampling)}}, true
}
