package conformance

import (
	"bytes"
	"strings"

	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
)

// Files makes the kit's test files of one media type. The kit uses no file of a third party: a new kind of driver (PDF, audio) adds a
// Files of its own. Every file but the one of Blank and Text is one the driver must refuse, and holds marker, a word that no refusal
// may repeat, somewhere in its content.
type Files interface {
	// MediaType is the media type the files are of, as a driver declares it.
	MediaType() string
	// Text makes a good file of one part (a page, a stretch of a recording, a sheet) for each of texts, holding that text in that
	// order. The text is UTF-8 with no line feed; it may hold control characters, which the maker puts in as far as its kind can.
	Text(texts []string) (File, error)
	// Blank makes a good file with nothing in it, such as a page with no text.
	Blank() ([]byte, error)
	// Truncated makes a good file and cuts it where nothing can be recovered: an engine that repairs what it can must find no text
	// in it, so that the driver refuses it. (A file that an engine repairs is text, and not this file.)
	Truncated(marker string) ([]byte, error)
	// Garbled makes a file that starts as a good one does and goes on with bytes that mean nothing.
	Garbled(marker string) ([]byte, error)
	// Encrypted makes a file that needs a password, or returns nil and no error when the kind has no such thing.
	Encrypted(marker string) ([]byte, error)
}

// OnePart is for [Files] of a kind that holds one part only, such as a picture: the kit then makes every good file of one part,
// and skips the case of the page limit.
type OnePart interface {
	Files
	OnePart()
}

// File is a good file and what an answer to it holds.
type File struct {
	Data []byte
	// Places are the places of the parts, one for each text, in order: a piece with no text, only its place.
	Places []*convertv1alpha1.Piece
}

// PlainMediaType is the media type of the format of the kit's own test driver (package plain). The format exists for tests only.
const PlainMediaType = "text/x-atoom-plain"

// Plain makes the files of the test format: lines "plain1", then for each page "page" and its lines "text ...", then "end";
// a line "locked" after the first says that it needs a password.
func Plain() Files { return plainFiles{} }

type plainFiles struct{}

func (plainFiles) MediaType() string { return PlainMediaType }

func (plainFiles) Text(texts []string) (File, error) {
	var b strings.Builder
	var f File
	b.WriteString("plain1\n")
	for i, t := range texts {
		b.WriteString("page\n")
		// A long text goes on over several lines of one page.
		for first := true; first || t != ""; first = false {
			n := min(len(t), 4000)
			for n < len(t) && t[n]&0xC0 == 0x80 {
				n--
			}
			b.WriteString("text " + t[:n] + "\n")
			t = t[n:]
		}
		f.Places = append(f.Places, &convertv1alpha1.Piece{Place: &convertv1alpha1.Piece_Page{Page: uint32(i + 1)}})
	}
	b.WriteString("end\n")
	f.Data = []byte(b.String())
	return f, nil
}

func (plainFiles) Blank() ([]byte, error) { return []byte("plain1\npage\nend\n"), nil }

func (plainFiles) Truncated(marker string) ([]byte, error) {
	return []byte("plain1\npage\ntext " + marker + "\ntex"), nil
}

func (plainFiles) Garbled(marker string) ([]byte, error) {
	return append([]byte("plain1\n"+marker+"\x00\xff\xfe"), bytes.Repeat([]byte{0x9c, 0x01, '\n', 0xf0}, 64)...), nil
}

func (plainFiles) Encrypted(marker string) ([]byte, error) {
	return []byte("plain1\nlocked\n" + marker + "\n"), nil
}
