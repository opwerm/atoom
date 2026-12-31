package openai

import (
	"bytes"
	"encoding/binary"
	"slices"
)

// kind is one kind of recording the driver sends on.
type kind struct {
	mediaType, extension string
	// plain says that a server reads it without a converter of its own, as the whisper.cpp server reads WAV, FLAC and MP3.
	plain bool
	// take looks at the start of a file and returns the bytes to send; false when the file is not of this kind.
	take func([]byte) ([]byte, bool)
}

// whole sends a file as it is when its start has the structure of the kind.
func whole(is func([]byte) bool) func([]byte) ([]byte, bool) {
	return func(b []byte) ([]byte, bool) { return b, is(b) }
}

// behindTags sends a file without its ID3v2 tags, when what is behind them has the structure of the kind.
func behindTags(is func([]byte) bool) func([]byte) ([]byte, bool) {
	return func(b []byte) ([]byte, bool) {
		rest, ok := untagged(b)
		return rest, ok && is(rest)
	}
}

// playlistWindow is how far into a file the words of a list are looked for: converters judge a file by its start.
const playlistWindow = 4 << 10

// playlistWords are the words by which a converter knows a list of other files or addresses: DASH, HLS, ffconcat, IMF and SDP.
// None of them is in a recording, save by intent.
var playlistWords = [][]byte{[]byte("<MPD"), []byte("#EXTM3U"), []byte("ffconcat"), []byte("<CompositionPlaylist"), []byte("c=IN IP")}

// hasPlaylistWord says that the bytes hold one of playlistWords near their start.
func hasPlaylistWord(sent []byte) bool {
	start := sent[:min(len(sent), playlistWindow)]
	return slices.ContainsFunc(playlistWords, func(word []byte) bool { return bytes.Contains(start, word) })
}

// kinds are told apart by their structure at the start, not by a word there alone, so that a playlist or a list of files with
// such a word in front of it is not sent. This narrows what reaches a server and does not close it: a converter picks its reader
// from the content, and a file that has the structure of a recording can still hold text that it takes for a playlist. The server
// needs its own restriction of the formats and protocols its converter opens.
var kinds = []kind{
	{"audio/ogg", "ogg", false, behindTags(isOgg)}, // voice messages: Opus in Ogg
	{"audio/wav", "wav", true, whole(isWAV)},
	{"audio/mpeg", "mp3", true, mpegFrames},
	{"audio/flac", "flac", true, behindTags(isFLAC)},
	{"audio/mp4", "m4a", false, whole(isMP4)},
	{"audio/webm", "webm", false, whole(isWebM)},
}

// MediaTypes are the kinds of recording the driver takes. Whether the server reads them is the server's build.
func MediaTypes() []string {
	out := make([]string, len(kinds))
	for i, k := range kinds {
		out[i] = k.mediaType
	}
	return out
}

// kindOf is the kind of the file and the bytes of it that are sent; false when the file is of no kind (the zero kind), or when
// the bytes to send hold the word of a playlist, whatever their kind.
func kindOf(data []byte) (kind, []byte, bool) {
	for _, k := range kinds {
		if sent, ok := k.take(data); ok {
			return k, sent, !hasPlaylistWord(sent)
		}
	}
	return kind{}, nil, false
}

// isOgg is the first page of a stream (RFC 3533): the capture pattern, version 0 and the flag of a first page.
func isOgg(b []byte) bool { return len(b) >= 27 && string(b[:5]) == "OggS\x00" && b[5]&0x02 != 0 }

// isWAV is a RIFF file of type WAVE with a format and a data chunk.
func isWAV(b []byte) bool {
	format, data := wavChunks(b)
	return format != nil && data != nil
}

// wavChunks are the body of the "fmt " chunk and of the first "data" chunk of a WAVE file, as far as the file holds them; nil
// when there is none.
func wavChunks(b []byte) (format, data []byte) {
	wavWalk(b, func(id string, body []byte) {
		switch {
		case id == "fmt " && format == nil && data == nil:
			format = body
		case id == "data" && data == nil:
			data = body
		}
	})
	return format, data
}

// wavWalk calls chunk for each chunk of a WAVE file, in their order. A "data" chunk whose length is 0 or past the end holds the
// rest of the file, as a recorder that was stopped leaves it.
func wavWalk(b []byte, chunk func(id string, body []byte)) {
	if len(b) < 12 || string(b[:4]) != "RIFF" || string(b[8:12]) != "WAVE" {
		return
	}
	for rest := b[12:]; len(rest) >= 8; {
		id, size := string(rest[:4]), uint64(binary.LittleEndian.Uint32(rest[4:]))
		rest = rest[8:]
		if id == "data" && size == 0 {
			size = uint64(len(rest))
		}
		n := min(size, uint64(len(rest)))
		chunk(id, rest[:n])
		rest = rest[min(size+size&1, uint64(len(rest))):] // chunks start at even places
	}
}

// isFLAC is the mark of the format and its first block, which is always the 34 bytes of STREAMINFO (RFC 9639).
func isFLAC(b []byte) bool {
	return len(b) >= 42 && string(b[:4]) == "fLaC" && b[4]&0x7f == 0 && b[5] == 0 && b[6] == 0 && b[7] == 34
}

// isMP4 is a file that starts with a whole "ftyp" box.
func isMP4(b []byte) bool {
	if len(b) < 16 || string(b[4:8]) != "ftyp" {
		return false
	}
	size := binary.BigEndian.Uint32(b)
	return size >= 16 && size <= 1024 && size%4 == 0 && uint64(size) <= uint64(len(b))
}

// isWebM is an EBML header (RFC 8794) that names the document type of WebM or Matroska.
func isWebM(b []byte) bool {
	if len(b) < 8 || string(b[:4]) != "\x1a\x45\xdf\xa3" {
		return false
	}
	head := b[4:min(len(b), 64)]
	// The element DocType: its number, its length in one or eight bytes, its value.
	_, doc, found := bytes.Cut(head, []byte{0x42, 0x82})
	if !found || len(doc) == 0 {
		return false
	}
	switch {
	case doc[0]&0x80 != 0:
		doc = doc[1:]
	case doc[0] == 0x01 && len(doc) >= 8:
		doc = doc[8:]
	default:
		return false
	}
	return bytes.HasPrefix(doc, []byte("webm")) || bytes.HasPrefix(doc, []byte("matroska"))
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

// silentMP3 is half a second of silence: frames of MPEG-1 layer III, mono, 128 kbit/s at 44.1 kHz, with nothing in them.
func silentMP3() []byte {
	const frames, length = 20, 417
	b := make([]byte, frames*length)
	for i := range frames {
		copy(b[i*length:], "\xff\xfb\x90\xc4")
	}
	return b
}

// silent is a sample of silence in the container of the media type, one of [MediaTypes].
func silent(mediaType string) []byte {
	switch mediaType {
	case "audio/wav":
		return silentWAV()
	case "audio/ogg":
		return silentOpus()
	case "audio/mpeg":
		return silentMP3()
	case "audio/flac":
		return silentFLAC()
	case "audio/mp4":
		return silentMP4()
	case "audio/webm":
		return silentWebM()
	}
	return nil
}

// oftenUnsupported says that many servers cannot read the container at all, so that a refused sample of it says nothing
// against the server.
func oftenUnsupported(mediaType string) bool {
	return mediaType == "audio/mp4" || mediaType == "audio/webm"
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
