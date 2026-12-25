package speechopenai

import (
	"bytes"
	"encoding/binary"
)

// kind is one kind of recording the driver sends on.
type kind struct {
	mediaType, extension string
	// plain says that a server reads it without a converter of its own, as the whisper.cpp server reads WAV, FLAC and MP3.
	plain bool
	is    func([]byte) bool
}

func starts(prefix string) func([]byte) bool {
	return func(b []byte) bool { return bytes.HasPrefix(b, []byte(prefix)) }
}

// kinds are told apart by their first bytes. A file of another sort, such as a playlist that a converter would follow to other
// files or addresses, is never sent.
var kinds = []kind{
	{"audio/ogg", "ogg", false, starts("OggS")}, // voice messages: Opus in Ogg
	{"audio/wav", "wav", true, func(b []byte) bool { return len(b) >= 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WAVE" }},
	{"audio/mpeg", "mp3", true, func(b []byte) bool {
		return bytes.HasPrefix(b, []byte("ID3")) || len(b) >= 2 && b[0] == 0xff && b[1]&0xe6 == 0xe2
	}},
	{"audio/flac", "flac", true, starts("fLaC")},
	{"audio/mp4", "m4a", false, func(b []byte) bool { return len(b) >= 8 && string(b[4:8]) == "ftyp" }},
	{"audio/webm", "webm", false, starts("\x1a\x45\xdf\xa3")},
}

// MediaTypes are the kinds of recording the driver takes. Whether the server reads them is the server's build.
func MediaTypes() []string {
	out := make([]string, len(kinds))
	for i, k := range kinds {
		out[i] = k.mediaType
	}
	return out
}

func kindOf(data []byte) (kind, bool) {
	for _, k := range kinds {
		if k.is(data) {
			return k, true
		}
	}
	return kind{}, false
}

// silentWAV is half a second of silence, 16 kHz mono.
func silentWAV() []byte {
	const rate, samples = 16000, 8000
	b := []byte("RIFF")
	b = binary.LittleEndian.AppendUint32(b, 36+2*samples)
	b = append(b, "WAVEfmt "...)
	for _, v := range []any{uint32(16), uint16(1), uint16(1), uint32(rate), uint32(2 * rate), uint16(2), uint16(16)} {
		b, _ = binary.Append(b, binary.LittleEndian, v) // fixed sizes: no error
	}
	b = append(b, "data"...)
	b = binary.LittleEndian.AppendUint32(b, 2*samples)
	return append(b, make([]byte, 2*samples)...)
}

// silentOpus is half a second of silence as Opus in Ogg, the form of a voice message (RFC 7845): the two header pages and one
// page of 25 frames of 20 ms.
func silentOpus() []byte {
	const frames, preSkip = 25, 312
	head := append([]byte("OpusHead"), 1, 1, preSkip&0xff, preSkip>>8, 0x80, 0xbb, 0, 0, 0, 0, 0)
	tags := append([]byte("OpusTags"), 5, 0, 0, 0, 'a', 't', 'o', 'o', 'm', 0, 0, 0, 0)
	audio := make([][]byte, frames)
	for i := range audio {
		audio[i] = []byte{0xf8, 0xff, 0xfe} // a frame of silence
	}
	out := oggPage(nil, 0x02, 0, 0, [][]byte{head})
	out = oggPage(out, 0, 0, 1, [][]byte{tags})
	return oggPage(out, 0x04, preSkip+frames*960, 2, audio)
}

// oggPage appends one page of packets, each below 255 bytes.
func oggPage(out []byte, flags byte, granule uint64, sequence uint32, packets [][]byte) []byte {
	start := len(out)
	out = append(out, "OggS\x00"...)
	out = append(out, flags)
	out = binary.LittleEndian.AppendUint64(out, granule)
	out = binary.LittleEndian.AppendUint32(out, 0x61746f6f) // the stream's number
	out = binary.LittleEndian.AppendUint32(out, sequence)
	out = append(out, 0, 0, 0, 0, byte(len(packets))) //nolint:gosec // the pages of the sample are small
	for _, p := range packets {
		out = append(out, byte(len(p))) //nolint:gosec // and their packets
	}
	for _, p := range packets {
		out = append(out, p...)
	}
	// The checksum of Ogg: CRC-32 with the polynomial 0x04c11db7, not reflected, over the page with zeros in its place.
	var crc uint32
	for _, b := range out[start:] {
		crc ^= uint32(b) << 24
		for range 8 {
			if crc&0x80000000 != 0 {
				crc = crc<<1 ^ 0x04c11db7
			} else {
				crc <<= 1
			}
		}
	}
	binary.LittleEndian.PutUint32(out[start+22:], crc)
	return out
}
