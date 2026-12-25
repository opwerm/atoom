package speechopenai

import (
	"encoding/binary"
	"testing"
)

func TestTheLengthThatAContainerSays(t *testing.T) {
	wav := silentWAV()
	stopped := append([]byte(nil), wav...)
	binary.LittleEndian.PutUint32(stopped[40:], 0) // a recorder that was stopped writes no length
	longer := append([]byte(nil), wav...)
	binary.LittleEndian.PutUint32(longer[40:], 1<<31) // a header that says more than the file holds

	// A second data chunk counts too.
	two := append(append([]byte(nil), wav...), wav[36:]...)

	flac := append([]byte("fLaC\x00\x00\x00\x22"), make([]byte, 34)...)
	binary.BigEndian.PutUint64(flac[18:], 48000<<44|1<<41|15<<36|48000*3600*5)
	noFlac := append([]byte("fLaC\x00\x00\x00\x22"), make([]byte, 34)...)

	page := func(out []byte, flags byte, granule uint64, serial byte, packet []byte) []byte {
		start := len(out)
		out = oggPage(out, flags, granule, 0, [][]byte{packet})
		out[start+14] = serial
		return out
	}
	head := []byte("OpusHead\x01\x01\x38\x01\x80\xbb\x00\x00\x00\x00\x00")
	opus := page(page(nil, 0x02, 0, 1, head), 0x04, 312+48000*7200, 1, []byte{0})
	chained := page(page(append([]byte(nil), opus...), 0x02, 0, 2, head), 0x04, 312+48000*10, 2, []byte{0})
	vorbis := page(page(nil, 0x02, 0, 1, []byte("\x01vorbis\x00\x00\x00\x00\x01\x44\xac\x00\x00")), 0x04, 44100*9, 1, []byte{0})
	junked := append(page(page(nil, 0x02, 0, 1, head), 0, 48312, 1, []byte{0}), "junk in between"...)
	junked = page(junked, 0x04, 312+48000*20, 1, []byte{0})

	for name, c := range map[string]struct {
		mediaType string
		data      []byte
		ms        uint64
		known     bool
	}{
		"WAV":                        {"audio/wav", wav, 500, true},
		"WAV of a stopped recorder":  {"audio/wav", stopped, 500, true},
		"WAV that says too much":     {"audio/wav", longer, 500, true},
		"WAV of two data chunks":     {"audio/wav", two, 1000, true},
		"FLAC":                       {"audio/flac", flac, 5 * 3600 * 1000, true},
		"FLAC with no count":         {"audio/flac", noFlac, 0, false},
		"Opus":                       {"audio/ogg", opus, 7200_000, true},
		"two chained streams":        {"audio/ogg", chained, 7210_000, true},
		"Vorbis":                     {"audio/ogg", vorbis, 9000, true},
		"bytes between pages":        {"audio/ogg", junked, 20_000, true},
		"the sample":                 {"audio/ogg", silentOpus(), 500, true},
		"MP3 is not read":            {"audio/mpeg", silentMP3(), 0, false},
		"Ogg of another kind of use": {"audio/ogg", page(nil, 0x02, 99, 1, []byte("other")), 0, false},
	} {
		if ms, known := duration(c.mediaType, c.data); ms != c.ms || known != c.known {
			t.Errorf("%s: %d %v, want %d %v", name, ms, known, c.ms, c.known)
		}
	}
}
