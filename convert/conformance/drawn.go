package conformance

import (
	"bytes"
	"strings"
)

// PageKind is what one page of a [Drawable] file looks like. Where a page has a picture that must be seen, the picture is light with
// a dark square in the upper left quarter of the page, clear of its edges, as a viewer shows the page.
type PageKind string

// The kinds of page of the cases of Draw. A page of any kind holds the text its [Page] names.
const (
	PageText        PageKind = ""            // no picture: the text alone, or nothing
	PageScan        PageKind = "scan"        // the picture over the whole page
	PageLines       PageKind = "lines"       // lines drawn on the page, no picture
	PageLogo        PageKind = "logo"        // a picture under a quarter of the page
	PageRotated     PageKind = "rotated"     // a scan stored sideways and turned upright by the page
	PageStamped     PageKind = "stamped"     // a scan with a dark stamp over its lower right quarter, such as an annotation
	PageTransparent PageKind = "transparent" // a picture whose light parts are transparent
	PageWhite       PageKind = "white"       // a picture over the whole page that is all white
	PageJunk        PageKind = "junk"        // a picture over the whole page whose bytes cannot be decoded
	PageHuge        PageKind = "huge"        // a scan on a page of some metres
	PageBomb        PageKind = "bomb"        // a picture that is too large to decode under the driver's memory
)

// Page is one page of a file made by [Drawable.Pages].
type Page struct {
	Kind PageKind
	Text string // the text of the page, seen or not; "" for none
}

// Drawable is for [Files] of a kind whose pages can be pictures, which a driver with drawing needs.
type Drawable interface {
	Files
	// Pages makes a good file of these pages, or returns nil and no error when the maker cannot make one of the kinds.
	Pages(pages []Page) ([]byte, error)
}

// DrawnMediaType is the media type of the format of the kit's test driver that draws (package drawn). The format exists for tests
// only.
const DrawnMediaType = "text/x-atoom-drawn"

// Drawn makes the files of that format: as [Plain], with the first line "drawn1", and a page line that may name its kind.
func Drawn() Drawable { return drawnFiles{} }

type drawnFiles struct{}

func (drawnFiles) MediaType() string { return DrawnMediaType }

// drawn gives a file of the plain format the first line of the drawn one.
func drawn(data []byte) []byte {
	if rest, ok := bytes.CutPrefix(data, []byte("plain1\n")); ok {
		return append([]byte("drawn1\n"), rest...)
	}
	return data
}

func (drawnFiles) Text(texts []string) (File, error) {
	f, err := Plain().Text(texts)
	f.Data = drawn(f.Data)
	return f, err
}

func (drawnFiles) Blank() ([]byte, error) {
	data, err := Plain().Blank()
	return drawn(data), err
}

func (drawnFiles) Truncated(marker string) ([]byte, error) {
	data, err := Plain().Truncated(marker)
	return drawn(data), err
}

func (drawnFiles) Garbled(marker string) ([]byte, error) {
	data, err := Plain().Garbled(marker)
	return drawn(data), err
}

func (drawnFiles) Encrypted(marker string) ([]byte, error) {
	data, err := Plain().Encrypted(marker)
	return drawn(data), err
}

func (drawnFiles) Pages(pages []Page) ([]byte, error) {
	var b strings.Builder
	b.WriteString("drawn1\n")
	for _, p := range pages {
		b.WriteString(strings.TrimRight("page "+string(p.Kind), " ") + "\n")
		if p.Text != "" {
			b.WriteString("text " + p.Text + "\n")
		}
	}
	b.WriteString("end\n")
	return []byte(b.String()), nil
}
