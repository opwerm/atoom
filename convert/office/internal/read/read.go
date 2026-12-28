// Package read reads the text out of an Office file, OOXML or OpenDocument, with Go's standard library alone (record 0091). The file
// may be hostile: every limit is checked while reading and never taken from what the file claims, nothing outside the file is
// opened, and no name in it is used as a path on a disk.
//
// An error says what kind of file it is, and nothing of its content.
package read

import (
	"errors"
	"strings"
	"unicode/utf8"

	"atoom.id/convert"
	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
)

// The errors of a file.
var (
	ErrKind      = errors.New("read: not a file of a kind that is read")
	ErrEncrypted = errors.New("read: the file needs a password")
	ErrBroken    = errors.New("read: the file is broken")
	ErrBound     = errors.New("read: the file is over a limit")
)

// errCut ends a reading whose text is full.
var errCut = errors.New("read: enough text")

// The media types that are read.
const (
	DOCX = "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	DOTX = "application/vnd.openxmlformats-officedocument.wordprocessingml.template"
	XLSX = "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	PPTX = "application/vnd.openxmlformats-officedocument.presentationml.presentation"
	ODT  = "application/vnd.oasis.opendocument.text"
	ODS  = "application/vnd.oasis.opendocument.spreadsheet"
	ODP  = "application/vnd.oasis.opendocument.presentation"
)

// MediaTypes are the media types that are read.
func MediaTypes() []string { return []string{DOCX, DOTX, XLSX, PPTX, ODT, ODS, ODP} }

// The units of the pieces ([convertv1alpha1.Section]).
const (
	UnitBody     = "body"
	UnitHeader   = "header"
	UnitFooter   = "footer"
	UnitNotes    = "notes"
	UnitComments = "comments"
	UnitSheet    = "sheet"
	UnitSlide    = "slide"
)

// Limits bound what is read of one file.
type Limits struct {
	Entries    int    // the entries of the zip
	PartBytes  uint64 // the unpacked bytes of one part
	TotalBytes uint64 // the unpacked bytes of all parts that are read, a part counted each time it is read
	Ratio      uint64 // the most unpacked bytes for one packed byte of a part, beyond its first RatioFree bytes
	RatioFree  uint64
	Depth      int // the elements inside each other
	Elements   int // the elements of all parts
	Attributes int // the attributes of all parts
	TokenBytes int // the bytes of one token: a tag with its attributes, or a run of text
	TextBytes  uint64
}

// DefaultLimits are the driver's limits but for TextBytes, which is the port's text_bytes.
func DefaultLimits() Limits {
	return Limits{
		Entries: 10_000, PartBytes: 128 << 20, TotalBytes: 256 << 20, Ratio: 200, RatioFree: 8 << 20,
		Depth: 256, Elements: 10_000_000, Attributes: 20_000_000, TokenBytes: 16 << 20, // no run of text is longer than the longest answer
		TextBytes: 256 << 10,
	}
}

// Result is the text of a file.
type Result struct {
	Pieces []*convertv1alpha1.Piece
	// Cut says that text was left out at the text limit.
	Cut bool
	// Unread says that the file holds, or may hold, text that is not read: a picture, a chart, an embedded object.
	Unread bool
}

// File reads the text of a file, which it knows by its bytes and by nothing else.
func File(data []byte, limits Limits) (Result, error) {
	o := &out{left: limits.TextBytes}
	err := file(data, limits, o)
	if err != nil && !errors.Is(err, errCut) {
		return Result{}, err
	}
	return Result{Pieces: o.pieces, Cut: o.cut, Unread: o.unread}, nil
}

func file(data []byte, limits Limits, o *out) error {
	if isCompound(data) {
		if encryptedPackage(data) {
			return ErrEncrypted
		}
		return ErrKind // an old binary document, or anything else in a compound file
	}
	p, err := open(data, limits)
	if err != nil {
		return err
	}
	if p.has("mimetype") {
		return p.odf(o)
	}
	return p.ooxml(o)
}

// out collects the pieces of a file.
type out struct {
	pieces      []*convertv1alpha1.Piece
	left        uint64 // the room of the text that is left, as convert.Cut counts it
	cut, unread bool
}

// text is one piece at work. The separator that is pending is written only before more text, so that a piece begins and ends with
// none.
type text struct {
	o      *out
	b      strings.Builder
	sep    string
	unit   string
	number uint32
	hidden bool
	// head is a line that is written before the first text, such as the name of a sheet.
	head string
}

func (o *out) text(unit string, number int) *text {
	return &text{o: o, unit: unit, number: uint32(number)} //nolint:gosec // bounded by the entries of the file
}

// add writes s after the pending separator. It returns errCut when the room is used up.
func (t *text) add(s string) error {
	if s == "" {
		return nil
	}
	// Blank space at the start of a line, such as the tab before the text of a footnote, is no text.
	if (t.b.Len() == 0 || t.sep == "\n") && strings.TrimSpace(s) == "" {
		return nil
	}
	if t.b.Len() == 0 {
		t.sep = ""
		around := uint64(convert.PieceBytes + len(t.unit))
		if around >= t.o.left {
			t.o.left, t.o.cut = 0, true
			return errCut
		}
		t.o.left -= around
		if t.head != "" {
			head := t.head
			t.head = ""
			if err := t.add(head); err != nil {
				return err
			}
			t.sep = "\n"
		}
	}
	if err := t.write(t.sep); err != nil {
		return err
	}
	t.sep = ""
	return t.write(s)
}

func (t *text) write(s string) error {
	if uint64(len(s)) <= t.o.left {
		t.o.left -= uint64(len(s))
		t.b.WriteString(s)
		return nil
	}
	n := int(t.o.left) //nolint:gosec // below len(s)
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	t.b.WriteString(s[:n])
	t.o.left, t.o.cut = 0, true
	return errCut
}

// line ends a paragraph or a row.
func (t *text) line() { t.sep = "\n" }

// space keeps two words apart, where nothing stronger does.
func (t *text) space() {
	if t.sep == "" {
		t.sep = " "
	}
}

// cell starts a cell of a row. An empty cell leaves its tab all the same.
func (t *text) cell(first bool) {
	if first {
		return
	}
	// Many empty cells cost no memory: the tabs that are pending are bounded.
	if len(t.sep) < 64 {
		t.sep = strings.TrimRight(t.sep, " ") + "\t"
	}
}

// done puts the piece among those of the file, when it holds text.
func (t *text) done() {
	if strings.TrimSpace(t.b.String()) == "" {
		return
	}
	t.o.pieces = append(t.o.pieces, &convertv1alpha1.Piece{
		Text: t.b.String(),
		Place: &convertv1alpha1.Piece_Section{Section: &convertv1alpha1.Section{
			Unit: t.unit, Number: t.number, Hidden: t.hidden,
		}},
	})
	t.b.Reset()
}

// distinct collects blocks of text that a file repeats, such as its headers: each is written once.
type distinct struct {
	t    *text
	seen map[string]bool
}

func (o *out) distinct(unit string) *distinct {
	return &distinct{t: o.text(unit, 1), seen: map[string]bool{}}
}

// block reads one block with fill, into a text of its own, and adds it when no block before held the same.
func (d *distinct) block(fill func(*text) error) error {
	o := &out{left: d.t.o.left}
	t := o.text(d.t.unit, 1)
	err := fill(t)
	d.t.o.unread = d.t.o.unread || o.unread
	if err != nil && !errors.Is(err, errCut) {
		return err
	}
	s := t.b.String()
	if strings.TrimSpace(s) != "" && !d.seen[s] {
		d.seen[s] = true
		d.t.line()
		if aerr := d.t.add(s); aerr != nil {
			return aerr
		}
	}
	if o.cut {
		d.t.o.cut = true
	}
	return err
}
