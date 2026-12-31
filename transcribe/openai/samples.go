package openai

// The samples of silence for FLAC, MP4 and WebM. As those of WAV, MP3 and Ogg in kinds.go, they are made here from the
// descriptions of the formats: no file of them is stored and no sound in them is anybody's.

import (
	"encoding/binary"
	"math"
)

// silentFLAC is half a second of silence, 16 kHz mono (RFC 9639): STREAMINFO and one frame that holds one value for all its
// samples. The MD5 of the samples is left at zero, which says that it was not computed.
func silentFLAC() []byte {
	const rate, samples, bits = 16000, 8000, 16
	// The last block of metadata is STREAMINFO: the smallest and the largest block, the sizes of the frames, which are not
	// said, the rate, one channel, the bits of a sample and the number of samples, and the MD5.
	b := append([]byte("fLaC"), 0x80, 0, 0, 34)
	b = binary.BigEndian.AppendUint16(b, samples)
	b = binary.BigEndian.AppendUint16(b, samples)
	b = append(b, 0, 0, 0, 0, 0, 0)
	b = binary.BigEndian.AppendUint64(b, rate<<44|(bits-1)<<36|samples)
	b = append(b, make([]byte, 16)...)
	// The frame: its header (the block's size follows, 16 kHz, mono, 16 bits, frame 0) and a constant subframe of the value 0.
	start := len(b)
	b = append(b, 0xff, 0xf8, 0x75, 0x08, 0)
	b = binary.BigEndian.AppendUint16(b, samples-1)
	b = append(b, byte(crc(b[start:], 8, 0x07))) //nolint:gosec // 8 bits
	b = append(b, 0, 0, 0)
	return binary.BigEndian.AppendUint16(b, uint16(crc(b[start:], 16, 0x8005))) //nolint:gosec // 16 bits
}

// crc is a CRC of the width, from 0 and not reflected, as FLAC has them.
func crc(data []byte, width int, polynomial uint32) uint32 {
	var c uint32
	top := uint32(1) << (width - 1)
	for _, b := range data {
		c ^= uint32(b) << (width - 8)
		for range 8 {
			if c&top != 0 {
				c = c<<1 ^ polynomial
			} else {
				c <<= 1
			}
		}
	}
	return c & (top<<1 - 1)
}

// silentWebM is half a second of silence as Opus in WebM: one track and one block that holds the 25 frames of 20 ms of the
// sample of Ogg.
func silentWebM() []byte {
	const frames, preSkip = 25, 312
	header := ebml(0x1a45dfa3,
		ebml(0x4286, []byte{1}), ebml(0x42f7, []byte{1}), ebml(0x42f2, []byte{4}), ebml(0x42f3, []byte{8}),
		ebml(0x4282, []byte("webm")), ebml(0x4287, []byte{4}), ebml(0x4285, []byte{2}))
	info := ebml(0x1549a966,
		ebml(0x2ad7b1, []byte{0x0f, 0x42, 0x40}), // a tick is a millisecond
		ebml(0x4489, binary.BigEndian.AppendUint64(nil, math.Float64bits(20*frames))),
		ebml(0x4d80, []byte("atoom")), ebml(0x5741, []byte("atoom")))
	head := append([]byte("OpusHead"), 1, 1, preSkip&0xff, preSkip>>8, 0x80, 0xbb, 0, 0, 0, 0, 0)
	tracks := ebml(0x1654ae6b, ebml(0xae,
		ebml(0xd7, []byte{1}), ebml(0x73c5, []byte{1}), ebml(0x83, []byte{2}), // number, identity, audio
		ebml(0x86, []byte("A_OPUS")), ebml(0x63a2, head),
		ebml(0x56aa, []byte{0x63, 0x2e, 0xa0}),       // the delay of the codec: preSkip in nanoseconds
		ebml(0x56bb, []byte{0x04, 0xc4, 0xb4, 0x00}), // and what to decode before a place that is sought: 80 ms
		ebml(0xe1, ebml(0xb5, binary.BigEndian.AppendUint64(nil, math.Float64bits(48000))), ebml(0x9f, []byte{1}))))
	// Track 1, at 0 ms, a key frame, with frames of one size.
	block := []byte{0x81, 0, 0, 0x84, frames - 1}
	for range frames {
		block = append(block, 0xf8, 0xff, 0xfe) // a frame of silence
	}
	cluster := ebml(0x1f43b675, ebml(0xe7, []byte{0}), ebml(0xa3, block))
	return append(header, ebml(0x18538067, info, tracks, cluster)...)
}

// ebml is an element (RFC 8794): its number, the length of its parts in one byte or two, and the parts.
func ebml(id uint32, parts ...[]byte) []byte {
	var out, body []byte
	for shift := 24; shift >= 0; shift -= 8 {
		if id>>shift != 0 {
			out = append(out, byte(id>>shift)) //nolint:gosec // one byte of the number
		}
	}
	for _, p := range parts {
		body = append(body, p...)
	}
	if n := len(body); n < 0x7f {
		out = append(out, 0x80|byte(n))
	} else {
		out = binary.BigEndian.AppendUint16(out, 0x4000|uint16(n)) //nolint:gosec // the sample is small
	}
	return append(out, body...)
}

// silentMP4 is half a second of silence as AAC-LC in MP4 (ISO 14496), 16 kHz mono: 8 frames of 1024 samples with no spectrum.
// The index is in front of the sound, so that a server can read it from a pipe.
func silentMP4() []byte {
	const rate, frames, length = 16000, 8, 1024
	frame := []byte{0, 0, 0, 7} // one channel with no scale factor band, and the end
	u32 := func(values ...uint32) []byte {
		var b []byte
		for _, v := range values {
			b = binary.BigEndian.AppendUint32(b, v)
		}
		return b
	}
	matrix := u32(0x10000, 0, 0, 0, 0x10000, 0, 0, 0, 0x40000000)
	ftyp := box("ftyp", []byte("M4A "), u32(0), []byte("M4A isom"))
	// The descriptors: the stream, its decoder (AAC, audio) with AudioSpecificConfig (LC, 16 kHz, mono), and the sync layer.
	esds := box("esds", u32(0), []byte{
		0x03, 25, 0, 1, 0,
		0x04, 17, 0x40, 0x15, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0,
		0x05, 2, 0x14, 0x08,
		0x06, 1, 2,
	})
	// Of a sound entry: the data reference, the channels, the bits of a sample and the rate.
	mp4a := box("mp4a", []byte{0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 0, 16, 0, 0, 0, 0}, u32(rate<<16), esds)
	moov := func(offset uint32) []byte {
		stbl := box("stbl",
			box("stsd", u32(0, 1), mp4a),
			box("stts", u32(0, 1, frames, length)),
			box("stsc", u32(0, 1, 1, frames, 1)),
			box("stsz", u32(0, uint32(len(frame)), frames)), //nolint:gosec // 4 bytes
			box("stco", u32(0, 1, offset)))
		minf := box("minf",
			box("smhd", u32(0, 0)),
			box("dinf", box("dref", u32(0, 1), box("url ", u32(1)))), // the sound is in this file
			stbl)
		mdia := box("mdia",
			box("mdhd", u32(0, 0, 0, rate, frames*length, 0x55c40000)), // the language is not determined
			box("hdlr", u32(0, 0), []byte("soun"), u32(0, 0, 0), []byte{0}),
			minf)
		const ms = frames * length * 1000 / rate
		// Enabled and in the film; track 1; its length; volume 1; no picture.
		tkhd := box("tkhd", u32(3, 0, 0, 1, 0, ms, 0, 0, 0), []byte{1, 0, 0, 0}, matrix, u32(0, 0))
		// A tick is a millisecond; speed and volume 1; the next track is 2.
		mvhd := box("mvhd", u32(0, 0, 0, 1000, ms, 0x10000), []byte{1, 0, 0, 0}, u32(0, 0), matrix, u32(0, 0, 0, 0, 0, 0, 2))
		return box("moov", mvhd, box("trak", tkhd, mdia))
	}
	offset := len(ftyp) + len(moov(0)) + 8
	out := append(ftyp, moov(uint32(offset))...) //nolint:gosec // the sample is small
	sound := make([][]byte, frames)
	for i := range sound {
		sound[i] = frame
	}
	return append(out, box("mdat", sound...)...)
}

// box is a box of MP4: its length, its type and its parts.
func box(kind string, parts ...[]byte) []byte {
	out := append(make([]byte, 4), kind...)
	for _, p := range parts {
		out = append(out, p...)
	}
	binary.BigEndian.PutUint32(out, uint32(len(out))) //nolint:gosec // the sample is small
	return out
}
