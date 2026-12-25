package conformance

import (
	"bytes"
	"strings"

	transcribev1alpha1 "atoom.id/transcribe/gen/atoom/transcribe/v1alpha1"
)

// Files makes the kit's test recordings of one media type. The kit uses no recording of a third party: a new kind of driver adds a
// Files of its own, with a stand-in for its engine that reads back what the file holds. Every file but those of Blank and Text is one
// the driver must refuse, and holds marker, a word that no refusal may repeat, somewhere in its content.
type Files interface {
	// MediaType is the media type the files are of, as a driver declares it.
	MediaType() string
	// Text makes a good recording of one stretch of speech for each of texts, saying that text in that order. The text is UTF-8
	// with no line feed; it may hold control characters, which the maker puts in as far as its kind can.
	Text(texts []string) (File, error)
	// Blank makes a good recording in which nothing is said.
	Blank() ([]byte, error)
	// Truncated makes a good recording and cuts it where nothing can be recovered, so that the driver refuses it.
	Truncated(marker string) ([]byte, error)
	// Garbled makes a file that starts as a good one does and goes on with bytes that mean nothing.
	Garbled(marker string) ([]byte, error)
}

// File is a good recording and what an answer to it holds.
type File struct {
	Data []byte
	// Times are the times of the stretches of speech, one for each text, in order.
	Times []*transcribev1alpha1.TimeSpan
}

// PlainMediaType is the media type of the format of the kit's own test driver (package plain). The format exists for tests only.
const PlainMediaType = "audio/x-atoom-plain"

// Plain makes the files of the test format: the line "plain1", then for each stretch of speech lines "say WORDS" closed by the line
// "stop", then "end". A stretch is one second.
func Plain() Files { return plainFiles{} }

type plainFiles struct{}

func (plainFiles) MediaType() string { return PlainMediaType }

func (plainFiles) Text(texts []string) (File, error) {
	var b strings.Builder
	var f File
	b.WriteString("plain1\n")
	for i, t := range texts {
		// A long text goes on over several lines of one stretch.
		for first := true; first || t != ""; first = false {
			n := min(len(t), 4000)
			for n < len(t) && t[n]&0xC0 == 0x80 {
				n--
			}
			b.WriteString("say " + t[:n] + "\n")
			t = t[n:]
		}
		b.WriteString("stop\n")
		start := uint64(i) * 1000 //nolint:gosec // an index
		f.Times = append(f.Times, &transcribev1alpha1.TimeSpan{StartMs: start, EndMs: start + 1000})
	}
	b.WriteString("end\n")
	f.Data = []byte(b.String())
	return f, nil
}

func (plainFiles) Blank() ([]byte, error) { return []byte("plain1\nend\n"), nil }

func (plainFiles) Truncated(marker string) ([]byte, error) {
	return []byte("plain1\nsay " + marker + "\nsa"), nil
}

func (plainFiles) Garbled(marker string) ([]byte, error) {
	return append([]byte("plain1\n"+marker+"\x00\xff\xfe"), bytes.Repeat([]byte{0x9c, 0x01, '\n', 0xf0}, 64)...), nil
}
