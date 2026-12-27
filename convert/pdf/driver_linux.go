//go:build linux

package pdf

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
	"unsafe"

	"connectrpc.com/connect"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"

	"atoom.id/convert"
	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
	"atoom.id/convert/gen/atoom/convert/v1alpha1/convertv1alpha1connect"
	"atoom.id/convert/pdf/internal/wire"
)

// Driver is the PDF driver. It keeps nothing of a file after its call.
type Driver struct {
	convertv1alpha1connect.UnimplementedConvertServiceHandler
	opts Options
	gate *convert.Gate

	// confined is how the self-test's child confined itself at start (wire.Ready).
	confined uint32
	// orphans says that the kernel lets no process ask for a signal at the death of its parent: see deathSignal.
	orphans bool

	mu  sync.Mutex // guards what is below; it is held for no work
	dir *engineDir // the compiled PDFium in use
	// sick says that the engine must pass its self-test again before it takes a file; recovering, that a call is at work on that.
	sick, recovering bool
}

var _ convertv1alpha1connect.ConvertServiceHandler = (*Driver)(nil)

// New makes a driver: it compiles PDFium into a directory of its own below the scratch and reads its self-test file. The caller
// calls Close when it has served its last call.
func New(ctx context.Context, opts Options) (*Driver, error) {
	opts, err := opts.withDefaults()
	if err != nil {
		return nil, err
	}
	gate, err := convert.NewGate([]string{MediaType}, opts.Limits, convert.WithDrawing(opts.drawing()))
	if err != nil {
		return nil, err
	}
	// The children start in /: a relative scratch would not be found there.
	if opts.Scratch, err = filepath.Abs(opts.Scratch); err != nil {
		return nil, fmt.Errorf("pdf: the scratch: %w", err)
	}
	d := &Driver{opts: opts, gate: gate, orphans: opts.AllowReadableChild && !deathSignal()}
	sweep(opts.Scratch)
	if d.dir, err = d.build(ctx); err != nil {
		return nil, err
	}
	res, err := d.selfTest(ctx)
	if err != nil {
		_ = d.Close()
		return nil, err
	}
	d.confined = res.confined
	landlock, seccomp := d.Confinement()
	if !landlock && !seccomp && !opts.AllowUnconfined {
		_ = d.Close()
		return nil, errors.New("pdf: this host gives neither Landlock nor seccomp, so nothing but WebAssembly would hold a child; " +
			"to run all the same, set --allow-unconfined (Options.AllowUnconfined)")
	}
	// The one choice for a host that lacks a part: the driver runs, and says so once, at start.
	if !landlock {
		opts.Logger.Warn("convert: no Landlock: a child that leaves WebAssembly could read the files of the driver's user")
	}
	if !seccomp {
		opts.Logger.Warn("convert: no seccomp: a child that leaves WebAssembly could start processes and use sockets")
	}
	return d, nil
}

// deathSignal says whether a process may ask for a signal at the death of its parent. AWS Lambda refuses every prctl, and a child that is
// started with the signal then does not start at all.
func deathSignal() bool {
	var now int32
	return !errors.Is(unix.Prctl(unix.PR_GET_PDEATHSIG, uintptr(unsafe.Pointer(&now)), 0, 0, 0), unix.EPERM) //nolint:gosec // the call's argument
}

// Confinement reports how the children confine themselves, beyond their limits and WebAssembly: it depends on the host.
func (d *Driver) Confinement() (landlock, seccomp bool) {
	return d.confined&wire.Landlock != 0, d.confined&wire.Seccomp != 0
}

// Close removes the driver's directory.
func (d *Driver) Close() error {
	d.mu.Lock()
	e := d.dir
	e.retired = true
	gone := e.users == 0
	d.mu.Unlock()
	if gone {
		e.remove()
	}
	return nil
}

// selfTest reads the self-test file as any file is read.
func (d *Driver) selfTest(ctx context.Context) (outcome, error) {
	file, err := memoryFile()
	if err != nil {
		return outcome{}, errEngine
	}
	defer func() { _ = file.Close() }()
	if _, err := file.Write(selfTestPDF()); err != nil {
		return outcome{}, errEngine
	}
	res, err := d.convertFile(ctx, file, 1)
	if err != nil {
		return outcome{}, fmt.Errorf("pdf: the self-test: %w", err)
	}
	if res.reason != "" || len(res.pages) != 1 || !bytes.Contains([]byte(res.pages[0].text), []byte(selfTestWord)) {
		return outcome{}, fmt.Errorf("pdf: the self-test failed (%q)", res.reason)
	}
	return res, nil
}

// healthy reports whether the engine can be used. The first call that finds it sick, or its compiled PDFium gone, brings it back;
// the calls that come meanwhile are told at once that it cannot work.
func (d *Driver) healthy(ctx context.Context) bool {
	e := d.use()
	intact := e.intact()
	d.done(e)

	d.mu.Lock()
	if intact && !d.sick {
		d.mu.Unlock()
		return true
	}
	d.sick = true
	if d.recovering {
		d.mu.Unlock()
		return false
	}
	d.recovering = true
	d.mu.Unlock()

	err := d.recover(context.WithoutCancel(ctx), intact)

	d.mu.Lock()
	d.recovering, d.sick = false, err != nil
	d.mu.Unlock()
	if err != nil {
		d.opts.Logger.Error("convert: the engine cannot work", "cause", err)
		return false
	}
	return true
}

// recover tries the self-test again, and when it fails or the compiled PDFium is not as it was, compiles a new one beside the old
// one and takes it in its place: a child that is at work on the old one goes on.
func (d *Driver) recover(ctx context.Context, intact bool) error {
	if intact {
		if _, err := d.selfTest(ctx); err == nil {
			return nil
		}
	}
	e, err := d.build(ctx)
	if err != nil {
		return err
	}
	d.swap(e)
	_, err = d.selfTest(ctx)
	return err
}

// suspect runs the self-test after a child that was killed for no known reason, and reports whether the engine still works.
func (d *Driver) suspect(ctx context.Context) bool {
	if _, err := d.selfTest(context.WithoutCancel(ctx)); err != nil {
		d.fallSick()
		return false
	}
	return true
}

func (d *Driver) fallSick() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sick = true
}

// memoryFile is a file with no name that lies in memory: nothing is left of it, and no other process finds it by a path.
func memoryFile() (*os.File, error) {
	fd, err := unix.MemfdCreate("pdf", unix.MFD_CLOEXEC)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), "pdf"), nil
}

// Handler returns the path and the handler of the service, for a server or socket.InProcess.
func (d *Driver) Handler() (string, http.Handler) {
	return convert.NewHandler(d, convert.Upload{})
}

// Capabilities says what the driver takes.
func (d *Driver) Capabilities(context.Context, *connect.Request[convertv1alpha1.CapabilitiesRequest]) (*connect.Response[convertv1alpha1.CapabilitiesResponse], error) {
	return connect.NewResponse(&convertv1alpha1.CapabilitiesResponse{
		MediaTypes: []string{MediaType},
		Engine:     d.engine(),
		Limits:     proto.CloneOf(d.opts.Limits),
		Build:      build,
		Data:       &convertv1alpha1.DataFlow{Reach: convertv1alpha1.Reach_REACH_MACHINE},
		Drawing:    d.opts.drawing(),
	}), nil
}

// drawing is what the driver says of its Draw.
func (o Options) drawing() *convertv1alpha1.Drawing {
	return &convertv1alpha1.Drawing{
		MediaTypes: []string{convert.PictureType}, MaxSide: o.MaxSide, Pages: o.DrawPages, Bytes: o.DrawBytes,
		WallMs: uint64(o.DrawWall / time.Millisecond), //nolint:gosec // at most a day
	}
}

func (d *Driver) engine() *convertv1alpha1.Engine {
	return &convertv1alpha1.Engine{Name: engineName, Version: PDFiumVersion, Service: d.opts.Service}
}

// Convert takes one file.
func (d *Driver) Convert(ctx context.Context, stream *connect.ClientStream[convertv1alpha1.ConvertRequest]) (*connect.Response[convertv1alpha1.ConvertResponse], error) {
	res, err := d.gate.Do(ctx, stream, func(src *convertv1alpha1.Source) (convert.Job, error) {
		f, err := memoryFile()
		if err != nil {
			return nil, err
		}
		return &job{d: d, file: f, first: max(src.GetFirstPage(), 1)}, nil
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(res), nil
}

// Draw takes one file and draws pages of it.
func (d *Driver) Draw(ctx context.Context, stream *connect.ClientStream[convertv1alpha1.DrawRequest]) (*connect.Response[convertv1alpha1.DrawResponse], error) {
	res, err := d.gate.Draw(ctx, stream, func(asked *convertv1alpha1.DrawSource) (convert.DrawJob, error) {
		f, err := memoryFile()
		if err != nil {
			return nil, err
		}
		side := asked.GetMaxSide()
		if side == 0 {
			side = min(drawnSide, d.opts.MaxSide)
		}
		return &drawJob{job: job{d: d, file: f}, pages: asked.GetPages(), side: side}, nil
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(res), nil
}

// job is one file in the driver's hands.
type job struct {
	d     *Driver
	file  *os.File
	size  uint64
	first uint32 // the page a Convert reads from
}

func (j *job) Write(p []byte) (int, error) {
	n, err := j.file.Write(p)
	j.size += uint64(n) //nolint:gosec // not negative
	return n, err
}

// Close drops the file.
func (j *job) Close() error { return j.file.Close() }

// header is how every PDF starts; it is all the driver reads of a file.
const header = "%PDF-"

// Convert reads the file in a child.
func (j *job) Convert(ctx context.Context) (res *convertv1alpha1.ConvertResponse, err error) {
	start := time.Now()
	unfinished := false // the child ended in its reading of the annotations
	defer func() {
		// Outcome, size and time, and nothing of the file.
		outcome := "text"
		var pages uint32
		if err != nil {
			outcome = convert.ReasonEngine
			var cerr *connect.Error
			if errors.As(err, &cerr) && cerr.Unwrap() != nil {
				outcome = cerr.Unwrap().Error() // the reason of convert.Refuse
			}
			if ctx.Err() != nil {
				outcome = "gone"
			}
		} else {
			pages = res.GetExtent().GetPagesRead()
		}
		if unfinished {
			outcome = "text, annotations unfinished"
		}
		j.d.opts.Logger.Info("convert", "outcome", outcome, "bytes", j.size, "pages", pages, "ms", time.Since(start).Milliseconds())
	}()

	if err := j.ready(ctx); err != nil {
		return nil, err
	}
	out, err := j.d.convertFile(ctx, j.file, j.first)
	unfinished = out.unfinished
	if out.reason == reasonRange && j.first > 1 {
		return nil, convert.RefuseFirstPage()
	}
	if err := j.d.refusal(ctx, out.reason, err); err != nil {
		return nil, err
	}
	return j.d.answer(out, j.first), nil
}

// ready reports why the file cannot be given to a child, or nil.
func (j *job) ready(ctx context.Context) error {
	var head [len(header)]byte
	if _, err := j.file.ReadAt(head[:], 0); err != nil || string(head[:]) != header {
		return convert.Refuse(convert.ReasonKind)
	}
	if !j.d.healthy(ctx) {
		return convert.Refuse(convert.ReasonEngine)
	}
	return nil
}

// refusal is the answer of a call whose child gave none, for its reason or the driver's error; nil when there is an answer.
func (d *Driver) refusal(ctx context.Context, reason string, err error) error {
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case err != nil:
		d.opts.Logger.Error("convert: the engine cannot work", "cause", err)
		d.fallSick()
		return convert.Refuse(convert.ReasonEngine)
	case reason == convert.ReasonKilled || reason == reasonRange: // a range that was not asked for is a child gone wrong
		if !d.suspect(ctx) {
			return convert.Refuse(convert.ReasonEngine)
		}
		return convert.Refuse(convert.ReasonKilled)
	case reason != "":
		return convert.Refuse(reason)
	}
	return nil
}

// drawJob is one file of which pages are drawn.
type drawJob struct {
	job
	pages []uint32
	side  uint32
}

// Draw draws the pages in a child.
func (j *drawJob) Draw(ctx context.Context) (res *convertv1alpha1.DrawResponse, err error) {
	start := time.Now()
	defer func() {
		// Outcome, size and time, and nothing of the file.
		outcome := "pictures"
		if err != nil {
			outcome = convert.ReasonEngine
			var cerr *connect.Error
			if errors.As(err, &cerr) && cerr.Unwrap() != nil {
				outcome = cerr.Unwrap().Error() // the reason of convert.Refuse
			}
			if ctx.Err() != nil {
				outcome = "gone"
			}
		}
		pages := len(res.GetPictures()) + len(res.GetBlankPages()) + len(res.GetFailedPages())
		j.d.opts.Logger.Info("draw", "outcome", outcome, "bytes", j.size, "pages", pages, "ms", time.Since(start).Milliseconds())
	}()
	if err := j.ready(ctx); err != nil {
		return nil, err
	}
	out, err := j.d.drawFile(ctx, j.file, j.pages, j.side)
	if out.reason == reasonRange {
		return nil, convert.RefusePages()
	}
	if err := j.d.refusal(ctx, out.reason, err); err != nil {
		return nil, err
	}
	res = &convertv1alpha1.DrawResponse{Engine: j.d.engine(), Build: build}
	for _, p := range out.pages {
		switch {
		case p.blank:
			res.BlankPages = append(res.BlankPages, p.number)
		case p.failed != "":
			res.FailedPages = append(res.FailedPages, &convertv1alpha1.FailedPage{Page: p.number, Reason: p.failed})
		default:
			res.Pictures = append(res.Pictures, &convertv1alpha1.PagePicture{
				Page: p.number, MediaType: convert.PictureType, Data: p.png, Width: p.width, Height: p.height,
			})
		}
	}
	return res, nil
}

// fitting are the notes that fit into what the text of the pages leaves of textBytes, as [convert.Cut] counts it: what the
// annotations show comes after its page in the answer, and never takes the place of the text of a later page. cut says that some
// did not fit.
func fitting(pages, notes []pageText, textBytes uint64) (kept []pageText, cut bool) {
	left := textBytes
	texts := make(map[uint32]bool, len(pages)) // the pages that have a piece of their own
	for _, p := range pages {
		if text := convert.Clean(p.text); text != "" {
			left -= min(left, uint64(len(text))+convert.PieceBytes)
			texts[p.number] = true
		}
	}
	for _, n := range notes {
		text := convert.Clean(n.text)
		if text == "" {
			continue
		}
		// The line feed that joins it to the text of its page, or a piece of its own.
		around := uint64(convert.PieceBytes)
		if texts[n.number] {
			around = 1
		}
		if around+uint64(len(text)) > left {
			if left > around {
				end := int(left - around) //nolint:gosec // below len(text)
				for end > 0 && !utf8.RuneStart(text[end]) {
					end--
				}
				if strings.TrimSpace(text[:end]) != "" {
					kept = append(kept, pageText{number: n.number, text: text[:end]})
				}
			}
			return kept, true
		}
		left -= around + uint64(len(text))
		kept = append(kept, pageText{number: n.number, text: text})
	}
	return kept, false
}

// withNotes puts what the annotations of a page show after the text of the page. Both are in the order of the pages.
func withNotes(pages, notes []pageText) []pageText {
	out := make([]pageText, 0, len(pages)+len(notes))
	for len(pages) > 0 || len(notes) > 0 {
		switch {
		case len(notes) == 0 || len(pages) > 0 && pages[0].number < notes[0].number:
			out, pages = append(out, pages[0]), pages[1:]
		case len(pages) == 0 || notes[0].number < pages[0].number:
			out, notes = append(out, notes[0]), notes[1:]
		default:
			out = append(out, pageText{number: pages[0].number, text: pages[0].text + "\n" + notes[0].text})
			pages, notes = pages[1:], notes[1:]
		}
	}
	return out
}

// answer makes the answer of what a child read from the page first.
func (d *Driver) answer(out outcome, first uint32) *convertv1alpha1.ConvertResponse {
	notes, notesCut := fitting(out.pages, out.notes, d.opts.Limits.GetTextBytes())
	pages := withNotes(out.pages, notes)
	pieces := make([]*convertv1alpha1.Piece, 0, len(pages))
	for _, p := range pages {
		pieces = append(pieces, &convertv1alpha1.Piece{Text: convert.Clean(p.text), Place: &convertv1alpha1.Piece_Page{Page: p.number}})
	}
	pieces, cut := convert.Cut(pieces, d.opts.Limits.GetTextBytes())
	limit := d.opts.Limits.GetPages()
	slices.Sort(out.picture)
	slices.Sort(out.pictureText)
	picture, pictureText, marksCut := convert.CutMarks(out.picture, out.pictureText)
	return &convertv1alpha1.ConvertResponse{
		Pieces: pieces,
		Extent: &convertv1alpha1.Extent{
			PagesTotal: out.total,
			PagesRead:  out.read,
			InputCut:   limit > 0 && uint64(out.total) > uint64(first)-1+uint64(limit),
			TextCut:    cut || notesCut || out.textCut,
			TextUnread: out.textUnread,
			MarksCut:   marksCut || out.marksCut,
			FirstPage:  first,
		},
		PicturePages:     picture,
		PictureTextPages: pictureText,
		Engine:           d.engine(),
		Build:            build,
	}
}
