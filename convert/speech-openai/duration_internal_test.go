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
	ten := []byte{0} // a packet of 10 ms: 480 samples
	// sound is a stream of Opus with a first page of sound that starts at the position from and a last one seconds later.
	sound := func(out []byte, serial byte, from, seconds uint64) []byte {
		out = page(out, 0x02, 0, serial, head)
		out = page(out, 0, from+312+480, serial, ten)
		return page(out, 0x04, from+312+48000*seconds, serial, ten)
	}
	vorbisHead := []byte("\x01vorbis\x00\x00\x00\x00\x01\x44\xac\x00\x00")
	vorbis := page(page(page(nil, 0x02, 0, 1, vorbisHead), 0, 1024, 1, ten), 0x04, 1024+44100*9, 1, ten)
	junked := append(page(page(nil, 0x02, 0, 1, head), 0, 312+480, 1, ten), "junk in between"...)
	junked = page(junked, 0x04, 312+48000*20, 1, ten)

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
		"Opus":                       {"audio/ogg", sound(nil, 1, 0, 7200), 7200_000, true},
		"two streams":                {"audio/ogg", sound(sound(nil, 1, 0, 10), 2, 0, 7), 10_000, true},
		"a later start":              {"audio/ogg", sound(nil, 1, 48000*3600, 5), 5000, true},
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

// What a page holds is read from its packets, those that start and end on it.
func TestTheSamplesOfOpusPackets(t *testing.T) {
	for name, c := range map[string]struct {
		lacing    []byte
		body      []byte
		continued bool
		want      int
	}{
		"10 ms of SILK":          {[]byte{1}, []byte{0}, false, 480},
		"two frames of 60 ms":    {[]byte{1}, []byte{3<<3 | 1}, false, 5760},
		"20 ms of hybrid":        {[]byte{1}, []byte{13 << 3}, false, 960},
		"50 frames of 20 ms":     {[]byte{2}, []byte{31<<3 | 3, 50}, false, 48000},
		"a count that is cut":    {[]byte{1}, []byte{31<<3 | 3}, false, 0},
		"a continued packet":     {[]byte{1, 1}, []byte{0, 0}, true, 480},
		"a packet that goes on":  {[]byte{1, 255}, make([]byte, 256), false, 480},
		"a page that is cut off": {[]byte{1, 9}, []byte{0}, false, 480},
	} {
		if got := opusSamples(c.lacing, c.body, c.continued); got != c.want {
			t.Errorf("%s: %d, want %d", name, got, c.want)
		}
	}
}
