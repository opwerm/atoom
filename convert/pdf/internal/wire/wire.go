// Package wire is what the child that reads a file tells the driver that started it: a few records on a pipe, and an exit status.
//
// The driver trusts none of it: the child reads a hostile file. A record has a kind, two numbers and, for a page, the bytes of its
// text.
package wire

import (
	"encoding/binary"
	"errors"
	"io"
)

// The kinds of a record.
const (
	// Ready comes first, before the child has looked at the file: B says how it confined itself ([Landlock], [Seccomp]). What a
	// child says on its standard error after it is not believed.
	Ready = 'R'
	// Header follows once the file is open: A is the pages of the file.
	Header = 'H'
	// Page is the text of one page: A is the page, from 1, and B is the bytes of text that follow.
	Page = 'P'
	// TextEnd follows the last page: A is the pages that were read, B says [Cut]. The text of the file's pages is then complete,
	// whatever becomes of the child afterwards.
	TextEnd = 'T'
	// Note is what the annotations of one page show, as a Page is its text. They follow TextEnd.
	Note = 'N'
	// NotesEnd follows the last Note: A is as of TextEnd, B says [Cut], [Unread] and [ToLook] of the text and the notes. The text
	// of the answer is then complete, whatever becomes of the child afterwards; what follows are the marks.
	NotesEnd = 'U'
	// Mark is a page that is a picture: A is the page, B says which list it is in ([MarkPicture], [MarkPictureText]).
	Mark = 'M'
	// MarksEnd follows the last Mark: A is the pages that were read, B says [MarksCut]. The marks are then complete, whatever
	// becomes of the child afterwards; what follows is the look at the drawings of fields with no value.
	MarksEnd = 'K'
	// End comes last: A is the pages that were read, B says what was not read ([Cut], [Unread]), with what the child learnt after
	// NotesEnd.
	End = 'E'

	// The records of a drawing, which follow Header. Each is one page that was asked for, in their order.
	//
	// Picture is the picture of a page: A is the page, and B is the bytes of PNG that follow.
	Picture = 'I'
	// Blank is a page that is one colour: A is the page.
	Blank = 'B'
	// Failed is a page that could not be drawn: A is the page, and B says why ([FailedLoad], [FailedPicture]).
	Failed = 'F'
	// DrawEnd comes last: A is the pages that were drawn, or named blank or failed.
	DrawEnd = 'D'
)

// The values of B of a Mark record.
const (
	MarkPicture     = 1
	MarkPictureText = 2
)

// The values of B of a Failed record.
const (
	FailedLoad    = 1
	FailedPicture = 2
)

// The bits of B of a TextEnd, NotesEnd, MarksEnd and End record.
const (
	Cut      = 1 << iota // text was left out at a limit
	Unread               // the file holds, or may hold, text that is not read on purpose
	MarksCut             // the marks leave pages out
	ToLook               // drawings are still to be looked at: a child that ends before End leaves them unread
)

// The bits of a Ready record.
const (
	Landlock = 1 << iota
	Seccomp
)

// The exit statuses of the child. Every other status, 1 and the 2 of the Go runtime among them, and every signal say that the
// child was killed or crashed.
const (
	ExitOK        = 0
	ExitEncrypted = 10 // the file needs a password
	ExitBroken    = 11 // PDFium cannot read the file
	ExitSetup     = 12 // the child could not set its limits or start PDFium: not the file's fault
	ExitMemory    = 14 // PDFium asked for more memory than it may have
	ExitTrap      = 15 // PDFium stopped in the middle of its work
	ExitRange     = 16 // the file does not have the pages that were asked for
)

// size is the length of a record's head: the kind and two numbers.
const size = 9

// Record is one record. Text is set for a Page, a Note and a Picture alone.
type Record struct {
	Kind byte
	A, B uint32
	Text []byte
}

// ErrFormat says that what was read is no record.
var ErrFormat = errors.New("wire: not a record")

// Write writes one record.
func Write(w io.Writer, r Record) error {
	var head [size]byte
	head[0] = r.Kind
	binary.BigEndian.PutUint32(head[1:], r.A)
	binary.BigEndian.PutUint32(head[5:], r.B)
	if _, err := w.Write(head[:]); err != nil {
		return err
	}
	if len(r.Text) == 0 {
		return nil
	}
	_, err := w.Write(r.Text)
	return err
}

// Read reads one record, with a text of at most limit bytes. At the clean end of the stream it returns io.EOF. A page whose text
// the stream does not hold to its end comes back with the part that is there and io.ErrUnexpectedEOF.
func Read(r io.Reader, limit int) (Record, error) {
	var head [size]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return Record{}, err
	}
	rec := Record{Kind: head[0], A: binary.BigEndian.Uint32(head[1:]), B: binary.BigEndian.Uint32(head[5:])}
	switch rec.Kind {
	case Ready, Header, TextEnd, NotesEnd, Mark, MarksEnd, End, Blank, Failed, DrawEnd:
		return rec, nil
	case Page, Note, Picture:
	default:
		return Record{}, ErrFormat
	}
	if uint64(rec.B) > uint64(limit) { //nolint:gosec // limit is not negative
		// The text cannot all be read within the bound: what fits is read, and the rest is for the caller to leave.
		rec.Text = make([]byte, limit)
		n, _ := io.ReadFull(r, rec.Text)
		rec.Text = rec.Text[:n]
		return rec, io.ErrUnexpectedEOF
	}
	rec.Text = make([]byte, rec.B)
	n, err := io.ReadFull(r, rec.Text)
	rec.Text = rec.Text[:n]
	if errors.Is(err, io.EOF) {
		err = io.ErrUnexpectedEOF
	}
	return rec, err
}
