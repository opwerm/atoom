package speechopenai

// The length of a recording, where its container says it, so that one that is longer than the driver takes is refused before it
// is sent: the server works through a whole file, also the part that is not kept. A header can lie, so the server needs a limit of
// its own. MP3, MP4 and WebM are not read.

import (
	"bytes"
	"encoding/binary"
	"math"
)

// duration is the length of the recording in milliseconds; false when the file does not say it.
func duration(mediaType string, b []byte) (uint64, bool) {
	var seconds float64
	switch mediaType {
	case "audio/wav":
		seconds = wavSeconds(b)
	case "audio/flac":
		// STREAMINFO: 20 bits of sample rate and, after 8 more, 36 bits of samples; 0 samples is not known.
		v := binary.BigEndian.Uint64(b[18:26])
		if rate := v >> 44; rate != 0 {
			seconds = float64(v&(1<<36-1)) / float64(rate)
		}
	case "audio/ogg":
		seconds = oggSeconds(b)
	}
	if !(seconds > 0) {
		return 0, false
	}
	return uint64(min(seconds*1000, math.MaxInt64)), true
}

// wavSeconds is the length of the samples of all data chunks of a file of PCM, float, A-law or mu-law; 0 for another format.
func wavSeconds(b []byte) float64 {
	format, _ := wavChunks(b)
	if len(format) < 16 {
		return 0
	}
	switch binary.LittleEndian.Uint16(format) {
	case 1, 3, 6, 7, 0xfffe:
	default:
		return 0
	}
	channels := float64(binary.LittleEndian.Uint16(format[2:]))
	rate := float64(binary.LittleEndian.Uint32(format[4:]))
	width := float64((int(binary.LittleEndian.Uint16(format[14:])) + 7) / 8)
	if channels*rate*width == 0 {
		return 0
	}
	length := 0
	wavWalk(b, func(id string, body []byte) {
		if id == "data" {
			length += len(body)
		}
	})
	return float64(length) / (channels * width) / rate
}

// oggSeconds adds up the streams of Opus and Vorbis: the last position of a page of each (RFC 7845 section 4, the position
// counts samples), over its sample rate.
func oggSeconds(b []byte) float64 {
	type stream struct{ rate, skip, last float64 }
	streams := map[uint32]*stream{}
	var total float64
	end := func(s *stream) {
		if s != nil && s.rate > 0 && s.last > s.skip {
			total += (s.last - s.skip) / s.rate
		}
	}
	for {
		i := bytes.Index(b, []byte("OggS\x00"))
		if i < 0 || len(b)-i < 27 {
			break
		}
		b = b[i:]
		head := 27 + int(b[26])
		if len(b) < head {
			break
		}
		size := 0
		for _, n := range b[27:head] {
			size += int(n)
		}
		body := b[head:min(head+size, len(b))]
		serial := binary.LittleEndian.Uint32(b[14:])
		if b[5]&0x02 != 0 { // the first page of a stream
			end(streams[serial])
			s := &stream{}
			switch {
			case len(body) >= 19 && string(body[:8]) == "OpusHead":
				s.rate, s.skip = 48000, float64(binary.LittleEndian.Uint16(body[10:]))
			case len(body) >= 16 && string(body[:7]) == "\x01vorbis":
				s.rate = float64(binary.LittleEndian.Uint32(body[12:]))
			}
			streams[serial] = s
		}
		// -1 says that no packet ends on the page.
		if granule := binary.LittleEndian.Uint64(b[6:]); granule <= math.MaxInt64 {
			if s := streams[serial]; s != nil {
				s.last = max(s.last, float64(granule))
			}
		}
		b = b[min(head+size, len(b)):]
	}
	for _, s := range streams {
		end(s)
	}
	return total
}
