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

// oggSeconds is the length of the longest stream of Opus or Vorbis, from where it starts to the last position of its pages
// (RFC 7845 section 4, the position counts samples). It does not say more than is sure: a stream that starts at a later position
// is measured from there, and streams are not added up, although chained ones follow one another.
func oggSeconds(b []byte) float64 {
	type stream struct {
		rate, skip, first, last float64
		opus, started           bool
	}
	streams := map[uint32]*stream{}
	var longest float64
	end := func(s *stream) {
		if s != nil && s.rate > 0 && s.started {
			longest = max(longest, (s.last-max(s.first, s.skip))/s.rate)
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
		lacing, size := b[27:head], 0
		for _, n := range lacing {
			size += int(n)
		}
		body := b[head:min(head+size, len(b))]
		serial := binary.LittleEndian.Uint32(b[14:])
		if b[5]&0x02 != 0 { // the first page of a stream
			end(streams[serial])
			s := &stream{}
			switch {
			case len(body) >= 19 && string(body[:8]) == "OpusHead":
				s.rate, s.skip, s.opus = 48000, float64(binary.LittleEndian.Uint16(body[10:])), true
			case len(body) >= 16 && string(body[:7]) == "\x01vorbis":
				s.rate = float64(binary.LittleEndian.Uint32(body[12:]))
			}
			streams[serial] = s
		}
		// The position is that of the end of the page: 0 on the pages of the headers, -1 when no packet ends on the page.
		if granule := binary.LittleEndian.Uint64(b[6:]); granule > 0 && granule <= math.MaxInt64 {
			if s := streams[serial]; s != nil {
				if !s.started {
					// Where the first page of sound starts: its position less what it holds, which Opus says in each packet.
					s.first, s.started = float64(granule), true
					if s.opus {
						s.first = max(s.first-float64(opusSamples(lacing, body, b[5]&0x01 != 0)), 0)
					}
				}
				s.last = max(s.last, float64(granule))
			}
		}
		b = b[min(head+size, len(b)):]
	}
	for _, s := range streams {
		end(s)
	}
	return longest
}

// opusSamples counts the samples at 48 kHz of the Opus packets that start and end on a page (RFC 6716 section 3.1): lacing are the
// lengths of its segments, and continued says that its first segment goes on with a packet of the page before.
func opusSamples(lacing, body []byte, continued bool) int {
	total, at, start := 0, 0, 0
	for _, n := range lacing {
		at += int(n)
		if n == 255 {
			continue
		}
		if !continued && start < at && at <= len(body) {
			total += opusPacketSamples(body[start:at])
		}
		continued, start = false, at
	}
	return total
}

// opusPacketSamples is what the first byte of a packet, and for more than two frames the second, say that it holds.
func opusPacketSamples(p []byte) int {
	config := int(p[0] >> 3)
	var frame int
	switch {
	case config < 12: // SILK: 10, 20, 40, 60 ms
		frame = [4]int{480, 960, 1920, 2880}[config&3]
	case config < 16: // hybrid: 10, 20 ms
		frame = [2]int{480, 960}[config&1]
	default: // CELT: 2.5, 5, 10, 20 ms
		frame = [4]int{120, 240, 480, 960}[config&3]
	}
	switch p[0] & 3 {
	case 0:
		return frame
	case 3:
		if len(p) < 2 {
			return 0
		}
		return frame * int(p[1]&0x3f)
	}
	return 2 * frame
}
