//go:build linux

// Package child is the process that reads one PDF: it sets its limits, starts PDFium as WebAssembly, confines itself, reads the
// file it was given as an open file, and writes the text of its pages as records (package wire) to standard output.
//
// It writes nothing about the file anywhere else: no log, no message.
package child

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/klippa-app/go-pdfium"
	pdfiumerrors "github.com/klippa-app/go-pdfium/errors"
	"github.com/klippa-app/go-pdfium/references"
	"github.com/klippa-app/go-pdfium/requests"
	"github.com/klippa-app/go-pdfium/webassembly"
	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
	"golang.org/x/sys/unix"

	"atoom.id/convert"
	"atoom.id/convert/confine"
	"atoom.id/convert/pdf/internal/wire"
)

// FileFD is the file descriptor the PDF is open on.
const FileFD = 3

// Config is what the driver tells a child, as arguments: its environment is empty.
type Config struct {
	Cache      string         // the directory of the compiled PDFium
	ModuleMax  uint64         // the most memory of the WebAssembly module, in bytes
	Bounds     confine.Bounds // the limits of the process
	Pages      uint64         // the pages that are read; 0 is all
	TextBytes  uint64         // the text that is kept: reading stops once it is passed
	OutputByte uint64         // the most bytes of text the child writes
	Walls      uint64         // the walls (confine.WallLandlock, confine.WallSeccomp) without which the child does not read the file
	// Wall is the wall time that the driver gives the child: the reading of annotations, and then the marking of pages, take a share
	// of it. 0 is none.
	Wall time.Duration
	// First is the first page that is read, from 1; 0 is 1. Pages counts from it.
	First uint64
	// Draw are the pages to draw, from 1 and rising, at most [convert.MaxDrawPages]. With them the child draws, and reads no text.
	Draw []uint32
	// Side is the longer side of a picture, in pixels.
	Side uint64
	// DrawBytes is the most bytes of pictures that the child writes.
	DrawBytes uint64
}

// Args are the arguments that say c.
func (c Config) Args() []string {
	pages := make([]string, len(c.Draw))
	for i, p := range c.Draw {
		pages[i] = strconv.FormatUint(uint64(p), 10)
	}
	return []string{
		"--cache", c.Cache, "--module-memory", strconv.FormatUint(c.ModuleMax, 10), "--data-memory", strconv.FormatUint(c.Bounds.Data, 10),
		"--cpu", strconv.FormatUint(c.Bounds.CPU, 10), "--readable=" + strconv.FormatBool(c.Bounds.Readable), "--pages", strconv.FormatUint(c.Pages, 10),
		"--text-bytes", strconv.FormatUint(c.TextBytes, 10), "--output-bytes", strconv.FormatUint(c.OutputByte, 10),
		"--walls", strconv.FormatUint(c.Walls, 10), "--wall", c.Wall.String(), "--first", strconv.FormatUint(c.First, 10),
		"--draw", strings.Join(pages, ","), "--side", strconv.FormatUint(c.Side, 10),
		"--draw-bytes", strconv.FormatUint(c.DrawBytes, 10),
	}
}

// Parse reads the arguments that [Config.Args] makes.
func Parse(args []string) (Config, error) {
	var c Config
	fs := flag.NewFlagSet("child", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&c.Cache, "cache", "", "")
	fs.Uint64Var(&c.ModuleMax, "module-memory", 0, "")
	fs.Uint64Var(&c.Bounds.Data, "data-memory", 0, "")
	fs.Uint64Var(&c.Bounds.CPU, "cpu", 0, "")
	fs.BoolVar(&c.Bounds.Readable, "readable", false, "")
	fs.Uint64Var(&c.Pages, "pages", 0, "")
	fs.Uint64Var(&c.TextBytes, "text-bytes", 0, "")
	fs.Uint64Var(&c.OutputByte, "output-bytes", 0, "")
	fs.Uint64Var(&c.Walls, "walls", 0, "")
	fs.DurationVar(&c.Wall, "wall", 0, "")
	fs.Uint64Var(&c.First, "first", 0, "")
	draw := fs.String("draw", "", "")
	fs.Uint64Var(&c.Side, "side", 0, "")
	fs.Uint64Var(&c.DrawBytes, "draw-bytes", 0, "")
	if err := fs.Parse(args); err != nil {
		return c, err
	}
	if *draw != "" {
		for _, s := range strings.Split(*draw, ",") {
			p, err := strconv.ParseUint(s, 10, 32)
			if err != nil || p == 0 || len(c.Draw) == convert.MaxDrawPages {
				return c, errors.New("child: wrong pages")
			}
			c.Draw = append(c.Draw, uint32(p))
		}
		if c.Side == 0 || c.Side > convert.MaxDrawSide || c.DrawBytes == 0 {
			return c, errors.New("child: wrong size of a drawing")
		}
	}
	if c.Cache == "" || fs.NArg() != 0 {
		return c, errors.New("child: wrong arguments")
	}
	return c, nil
}

// setup says on the standard error why the engine could not be made ready, for the driver's log. It is called before the file is
// read, so that nothing of a file can be in what it says.
func setup(stage string, err error) int {
	_, _ = fmt.Fprintf(os.Stderr, "%s: %v\n", stage, err)
	return wire.ExitSetup
}

// Prepare compiles PDFium into the directory, so that a child only reads it. It reads no file of a caller.
func Prepare(args []string) int {
	c, err := Parse(args)
	if err != nil {
		return setup("arguments", err)
	}
	var exhausted atomic.Bool
	if _, err := start(c, allocator(c.ModuleMax, &exhausted)); err != nil {
		return setup("compile", err)
	}
	return wire.ExitOK
}

// Run reads the file on [FileFD] and returns the exit status.
func Run(args []string) int {
	began := time.Now()
	c, err := Parse(args)
	if err != nil {
		return setup("arguments", err)
	}
	if err := confine.Confine(c.Bounds); err != nil {
		return setup("limits", err)
	}
	confined, err := confine.Lock(c.Cache)
	if err != nil {
		return setup("Landlock", err)
	}
	if missing := c.Walls &^ uint64(confined); missing != 0 {
		return setup("walls", fmt.Errorf("the driver's children had walls %d at start, this one has %d", c.Walls, confined))
	}
	var exhausted atomic.Bool
	instance, err := start(c, allocator(c.ModuleMax, &exhausted))
	if err != nil {
		return setup("start", err)
	}
	// Said before the file is looked at: from here on the driver takes nothing this process says on its standard error.
	if wire.Write(os.Stdout, wire.Record{Kind: wire.Ready, B: confined}) != nil {
		return wire.ExitSetup
	}
	out := bufio.NewWriterSize(os.Stdout, 64<<10)
	var code int
	if len(c.Draw) > 0 {
		code = draw(c, instance, out, exhausted.Load)
	} else {
		code = read(c, instance, out, began, exhausted.Load)
	}
	// A memory that could not grow may have left PDFium with less than the file holds, whatever it said afterwards.
	if exhausted.Load() {
		return wire.ExitMemory
	}
	if code == wire.ExitOK && out.Flush() != nil {
		return wire.ExitSetup
	}
	return code
}

// start makes the one PDFium instance of this process, with no directory of the host mounted and the memory that alloc gives.
func start(c Config, alloc experimental.MemoryAllocator) (pdfium.Pdfium, error) {
	cache, err := wazero.NewCompilationCacheWithDir(c.Cache)
	if err != nil {
		return nil, err
	}
	pool, err := webassembly.Init(webassembly.Config{
		Context: experimental.WithMemoryAllocator(context.Background(), alloc),
		MinIdle: 1, MaxIdle: 1, MaxTotal: 1,
		RuntimeConfig: wazero.NewRuntimeConfig().
			WithCoreFeatures(api.CoreFeaturesV2 | experimental.CoreFeaturesExceptionHandling).
			WithCompilationCache(cache),
		FSConfig: wazero.NewFSConfig(),
		Stdout:   io.Discard,
		Stderr:   io.Discard,
	})
	if err != nil {
		return nil, err
	}
	return pool.GetInstance(30 * time.Second)
}

// failure is the exit status of an error of a call into PDFium: an error that PDFium reports, or a stop of the module (a trap).
func failure(err error) int {
	switch {
	case errors.Is(err, pdfiumerrors.ErrPassword), errors.Is(err, pdfiumerrors.ErrSecurity):
		return wire.ExitEncrypted
	case errors.Is(err, pdfiumerrors.ErrFormat), errors.Is(err, pdfiumerrors.ErrFile), errors.Is(err, pdfiumerrors.ErrUnknown),
		errors.Is(err, pdfiumerrors.ErrPage), errors.Is(err, pdfiumerrors.ErrUnexpected), errors.Is(err, pdfiumerrors.ErrSuccess):
		return wire.ExitBroken
	}
	return wire.ExitTrap
}

// file maps the PDF, so that it takes no memory of the Go heap.
func file() ([]byte, error) {
	var st unix.Stat_t
	if err := unix.Fstat(FileFD, &st); err != nil {
		return nil, err
	}
	if st.Size <= 0 {
		return nil, errors.New("child: no file")
	}
	return unix.Mmap(FileFD, 0, int(st.Size), unix.PROT_READ, unix.MAP_PRIVATE)
}

// maxFailedPages is after how many pages that failed, with none that worked, the file is given up.
const maxFailedPages = 100

// open opens the file and returns the document and the number of its pages. Nothing is closed: the process ends with the file, and
// its memory with it. A status other than ExitOK is the answer.
func open(inst pdfium.Pdfium) (references.FPDF_DOCUMENT, int, int) {
	data, err := file()
	if err != nil {
		return "", 0, wire.ExitSetup
	}
	doc, err := inst.OpenDocument(&requests.OpenDocument{File: &data})
	if err != nil {
		return "", 0, failure(err)
	}
	count, err := inst.FPDF_GetPageCount(&requests.FPDF_GetPageCount{Document: doc.Document})
	if err != nil {
		return "", 0, failure(err)
	}
	return doc.Document, max(count.PageCount, 0), wire.ExitOK
}

// read writes the records of the file: the text of the pages first, then what their annotations show, then which pages are
// pictures. began is when the child started, and exhausted says that a growth of the memory was refused.
func read(c Config, inst pdfium.Pdfium, out *bufio.Writer, began time.Time, exhausted func() bool) int {
	doc, total, status := open(inst)
	if status != wire.ExitOK {
		return status
	}
	first := 0 // the index of the first page that is read
	if c.First > 1 {
		if c.First > uint64(total) { //nolint:gosec // not negative
			return wire.ExitRange
		}
		first = int(c.First) - 1 //nolint:gosec // at most total
	}
	if wire.Write(out, wire.Record{Kind: wire.Header, A: uint32(total)}) != nil { //nolint:gosec // PDFium's page count is an int32
		return wire.ExitSetup
	}
	limit := total
	if c.Pages > 0 && uint64(limit-first) > c.Pages { //nolint:gosec // not negative
		limit = first + int(c.Pages) //nolint:gosec // below total
	}
	var (
		kept, written uint64
		pages, failed int
		cut           bool
		annotated     []int // the pages that have annotations
		few, many     []int // the pages to mark, by the characters of their text
	)
	for i := first; i < limit && !cut; i++ {
		// A page with no text of its own still costs a record head; the rest of the output is text.
		text, more, annots, err := page(inst, requests.FPDF_LoadPage{Document: doc, Index: i}, c.OutputByte-written)
		if err != nil {
			if code := failure(err); code == wire.ExitTrap {
				return code
			}
			// PDFium cannot read this page. The others keep their numbers, and this one has no text.
			failed++
			pages++
			if failed == maxFailedPages && failed == pages {
				return wire.ExitBroken
			}
			continue
		}
		pages++
		cut = more
		if annots {
			annotated = append(annotated, i)
		}
		text = convert.Clean(unhyphen(text))
		switch {
		case enoughText(text):
			many = append(many, i)
		case !more: // of a page that is cut, too few characters says nothing
			few = append(few, i)
		}
		if strings.TrimSpace(text) == "" {
			continue
		}
		if wire.Write(out, wire.Record{Kind: wire.Page, A: uint32(i + 1), B: uint32(len(text)), Text: []byte(text)}) != nil { //nolint:gosec // bounded
			return wire.ExitSetup
		}
		written += uint64(len(text))
		kept += uint64(len(text)) + convert.PieceBytes
		if kept > c.TextBytes {
			// The driver cuts at the limit; what follows would only be thrown away.
			cut = true
		}
	}
	if pages > 0 && failed == pages {
		return wire.ExitBroken
	}
	// A refused growth of the memory can have cost text of a page.
	if exhausted() {
		return wire.ExitMemory
	}
	// The page text is sent off before the annotations are looked at: a child that ends from here on has given it.
	done := wire.Record{Kind: wire.TextEnd, A: uint32(pages)}
	if cut {
		done.B = wire.Cut
	}
	if wire.Write(out, done) != nil || out.Flush() != nil {
		return wire.ExitSetup
	}
	cpu := time.Duration(c.Bounds.CPU) * time.Second //nolint:gosec // seconds of the driver's setting
	annots := &annotations{inst: inst, doc: doc, stop: share(c.Wall, cpu, began)}
	more, status := annotate(c, annots, out, annotated, c.OutputByte-written, exhausted)
	if status != wire.ExitOK {
		return status
	}
	noted := wire.Record{Kind: wire.NotesEnd, A: done.A, B: done.B}
	if more {
		noted.B |= wire.Cut
	}
	if annots.unread {
		noted.B |= wire.Unread
	} else if len(annots.blank) > 0 {
		noted.B |= wire.ToLook
	}
	// The text is complete and sent off before the pages are marked: a child that ends from here on has given it all.
	if wire.Write(out, noted) != nil || out.Flush() != nil {
		return wire.ExitSetup
	}
	marked := &marker{inst: inst, doc: doc, out: out, exhausted: exhausted, stop: share(c.Wall, cpu, began)}
	if status := marked.mark(few, many); status != wire.ExitOK {
		return status
	}
	marks := wire.Record{Kind: wire.MarksEnd, A: done.A}
	if marked.cut {
		marks.B = wire.MarksCut
	}
	// The marks are complete and sent off before the drawings are looked at: a child that ends from here on has given them all.
	if wire.Write(out, marks) != nil || out.Flush() != nil {
		return wire.ExitSetup
	}
	// Last: whether a widget with no value shows text all the same. It gives the mark alone. It has a share of its own of the time
	// that is left, so that what the marks took of the reading's share is not taken from it.
	annots.stop = share(c.Wall, cpu, began)
	if status := annots.lookAtDrawings(more); status != wire.ExitOK {
		return status
	}
	end := wire.Record{Kind: wire.End, A: done.A, B: noted.B &^ wire.ToLook}
	if annots.unread {
		end.B |= wire.Unread
	}
	if wire.Write(out, end) != nil {
		return wire.ExitSetup
	}
	return wire.ExitOK
}

// page is the text of one page: PDFium's text in its own order, every character it has but those with no code. It is at most room
// bytes; more says that the page holds more. annotated says that the page has annotations, which are read later (annotate).
func page(inst pdfium.Pdfium, ref requests.FPDF_LoadPage, room uint64) (text string, more, annotated bool, err error) {
	loaded, err := inst.FPDF_LoadPage(&ref)
	if err != nil {
		return "", false, false, err
	}
	defer func() { _, _ = inst.FPDF_ClosePage(&requests.FPDF_ClosePage{Page: loaded.Page}) }()
	tp, err := inst.FPDFText_LoadPage(&requests.FPDFText_LoadPage{Page: requests.Page{ByReference: &loaded.Page}})
	if err != nil {
		return "", false, false, err
	}
	defer func() { _, _ = inst.FPDFText_ClosePage(&requests.FPDFText_ClosePage{TextPage: tp.TextPage}) }()
	n, err := inst.FPDFText_CountChars(&requests.FPDFText_CountChars{TextPage: tp.TextPage})
	if err != nil {
		return "", false, false, err
	}
	text, more, err = join(n.Count, room, func(i int) (rune, error) {
		u, err := inst.FPDFText_GetUnicode(&requests.FPDFText_GetUnicode{TextPage: tp.TextPage, Index: i})
		if err != nil {
			return 0, err
		}
		return rune(u.Unicode), nil //nolint:gosec // a value that is no rune is written as U+FFFD
	})
	if err != nil || more {
		return text, more, false, err
	}
	count, err := inst.FPDFPage_GetAnnotCount(&requests.FPDFPage_GetAnnotCount{Page: requests.Page{ByReference: &loaded.Page}})
	if err != nil {
		if benign(err) {
			return text, false, false, nil
		}
		return "", false, false, err
	}
	return text, false, count.Count > 0, nil
}

// join makes a text of the n values that unit gives, at most room bytes of it. PDFium gives a character beyond the first plane as
// the two halves of its UTF-16 form: they are one character here. A half with no other half is written as U+FFFD, and a value 0
// (no code) is left out.
func join(n int, room uint64, unit func(i int) (rune, error)) (text string, more bool, err error) {
	var b strings.Builder
	for i := 0; i < n; i++ {
		c, err := unit(i)
		if err != nil {
			return "", false, err
		}
		if c == 0 {
			continue
		}
		if utf16.IsSurrogate(c) {
			// DecodeRune gives U+FFFD for anything but a high half followed by a low one.
			joined := utf8.RuneError
			if i+1 < n {
				next, err := unit(i + 1)
				if err != nil {
					return "", false, err
				}
				joined = utf16.DecodeRune(c, next)
			}
			if joined != utf8.RuneError {
				i++
			}
			c = joined
		}
		if size := max(utf8.RuneLen(c), 3); uint64(b.Len()+size) > room { //nolint:gosec // not negative
			return b.String(), true, nil
		}
		b.WriteRune(c)
	}
	return b.String(), false, nil
}
