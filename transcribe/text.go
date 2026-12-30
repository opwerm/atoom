package transcribe

import (
	"unicode/utf8"

	transcribev1alpha1 "atoom.id/transcribe/gen/atoom/transcribe/v1alpha1"
)

// SegmentBytes is what a segment counts towards text_bytes besides its text: the room its times, its estimates and its framing take
// in an answer. It keeps an answer of many small segments within twice text_bytes, also in JSON.
const SegmentBytes = 128

// MaxUnread is the most times of Extent.unread in one answer. They do not count towards text_bytes: so many fit into the 64 KiB
// that an answer has besides its segments.
const MaxUnread = 1 << 10

// Cut keeps the segments that fit into textBytes, in their order, and cuts the text of the last one on a character boundary. A
// segment counts the bytes of its text and [SegmentBytes]. A segment with no text is left out. cut says that text was dropped. The
// segment that is cut is changed in place.
func Cut(segments []*transcribev1alpha1.Segment, textBytes uint64) (kept []*transcribev1alpha1.Segment, cut bool) {
	left := textBytes
	for _, s := range segments {
		text := s.GetText()
		if text == "" {
			continue
		}
		if SegmentBytes+uint64(len(text)) > left {
			if left > SegmentBytes {
				n := int(left - SegmentBytes) //nolint:gosec // below len(text)
				for n > 0 && !utf8.RuneStart(text[n]) {
					n--
				}
				if n > 0 {
					s.Text = text[:n]
					kept = append(kept, s)
				}
			}
			return kept, true
		}
		left -= SegmentBytes + uint64(len(text))
		kept = append(kept, s)
	}
	return kept, false
}
