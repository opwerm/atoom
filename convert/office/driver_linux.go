//go:build linux

package office

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"atoom.id/convert"
	"atoom.id/convert/confine"
	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
	"atoom.id/convert/gen/atoom/convert/v1alpha1/convertv1alpha1connect"
	"atoom.id/convert/office/internal/read"
)

// Driver is the driver for Office files. It keeps nothing of a file after its call.
type Driver struct {
	convertv1alpha1connect.UnimplementedConvertServiceHandler
	opts Options
	gate *convert.Gate

	// walls is how the self-test's child confined itself at start.
	walls uint32
	// orphans says that the kernel lets no process ask for a signal at the death of its parent: see confine.DeathSignal.
	orphans bool

	mu sync.Mutex // guards sick; it is held for no work
	// sick says that the self-test must pass again before the driver takes a file.
	sick bool
}

var _ convertv1alpha1connect.ConvertServiceHandler = (*Driver)(nil)

// errEngine marks a failure that is the driver's or its engine's, not the file's.
var errEngine = errors.New("office: the engine cannot work")

// New makes a driver and reads its self-test file in a child.
func New(ctx context.Context, opts Options) (*Driver, error) {
	opts, err := opts.withDefaults()
	if err != nil {
		return nil, err
	}
	gate, err := convert.NewGate(read.MediaTypes(), opts.Limits)
	if err != nil {
		return nil, err
	}
	d := &Driver{opts: opts, gate: gate, orphans: opts.AllowReadableChild && !confine.DeathSignal()}
	if d.walls, err = d.selfTest(ctx); err != nil {
		return nil, err
	}
	landlock, seccomp := d.Confinement()
	if !landlock && !seccomp && !opts.AllowUnconfined {
		return nil, errors.New("office: this host gives neither Landlock nor seccomp, so nothing but its limits would hold a child; " +
			"to run all the same, set --allow-unconfined (Options.AllowUnconfined)")
	}
	// The one choice for a host that lacks a part: the driver runs, and says so once, at start.
	if !landlock {
		opts.Logger.Warn("convert: no Landlock: a child that is taken over could read the files of the driver's user")
	}
	if !seccomp {
		opts.Logger.Warn("convert: no seccomp: a child that is taken over could start processes and use sockets")
	}
	return d, nil
}

// Confinement reports how the children confine themselves, beyond their limits: it depends on the host.
func (d *Driver) Confinement() (landlock, seccomp bool) {
	return d.walls&confine.WallLandlock != 0, d.walls&confine.WallSeccomp != 0
}

// Handler returns the path and the handler of the service, for a server or socket.InProcess.
func (d *Driver) Handler() (string, http.Handler) {
	return convert.NewHandler(d, convert.Upload{})
}

func (d *Driver) engine() *convertv1alpha1.Engine {
	return &convertv1alpha1.Engine{Name: engineName, Version: engineVersion(), Service: d.opts.Service}
}

// Capabilities says what the driver takes.
func (d *Driver) Capabilities(context.Context, *connect.Request[convertv1alpha1.CapabilitiesRequest]) (*connect.Response[convertv1alpha1.CapabilitiesResponse], error) {
	return connect.NewResponse(&convertv1alpha1.CapabilitiesResponse{
		MediaTypes: read.MediaTypes(),
		Engine:     d.engine(),
		Limits:     proto.CloneOf(d.opts.Limits),
		Build:      build,
		Data:       &convertv1alpha1.DataFlow{Reach: convertv1alpha1.Reach_REACH_MACHINE},
	}), nil
}

// Convert takes one file.
func (d *Driver) Convert(ctx context.Context, stream *connect.ClientStream[convertv1alpha1.ConvertRequest]) (*connect.Response[convertv1alpha1.ConvertResponse], error) {
	res, err := d.gate.Do(ctx, stream, func(*convertv1alpha1.Source) (convert.Job, error) {
		f, err := confine.MemoryFile("office")
		if err != nil {
			return nil, err
		}
		return &job{d: d, file: f}, nil
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(res), nil
}

// job is one file in the driver's hands.
type job struct {
	d    *Driver
	file *os.File
	size uint64
}

func (j *job) Write(p []byte) (int, error) {
	n, err := j.file.Write(p)
	j.size += uint64(n) //nolint:gosec // not negative
	return n, err
}

// Close drops the file.
func (j *job) Close() error { return j.file.Close() }

// The first bytes of the two kinds of file that the driver gives to a child: a zip, and a compound file, which may be an encrypted
// document. Everything else is of no kind that it reads.
var magics = []string{"PK\x03\x04", "\xd0\xcf\x11\xe0\xa1\xb1\x1a\xe1"}

func (j *job) known() bool {
	var head [8]byte
	n, err := j.file.ReadAt(head[:], 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return false
	}
	for _, m := range magics {
		if strings.HasPrefix(string(head[:n]), m) {
			return true
		}
	}
	return false
}

// Convert reads the file in a child.
func (j *job) Convert(ctx context.Context) (res *convertv1alpha1.ConvertResponse, err error) {
	start := time.Now()
	defer func() {
		// Outcome, size and time, and nothing of the file.
		outcome := "text"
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
		j.d.opts.Logger.Info("convert", "outcome", outcome, "bytes", j.size, "ms", time.Since(start).Milliseconds())
	}()
	if !j.known() {
		return nil, convert.Refuse(convert.ReasonKind)
	}
	if !j.d.healthy(ctx) {
		return nil, convert.Refuse(convert.ReasonEngine)
	}
	out, _, reason, err := j.d.read(ctx, j.file)
	switch {
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case err != nil:
		j.d.opts.Logger.Error("convert: the engine cannot work", "cause", err)
		j.d.setSick(true)
		return nil, convert.Refuse(convert.ReasonEngine)
	case reason == convert.ReasonKilled:
		if _, err := j.d.selfTest(context.WithoutCancel(ctx)); err != nil {
			j.d.setSick(true)
			return nil, convert.Refuse(convert.ReasonEngine)
		}
		return nil, convert.Refuse(convert.ReasonKilled)
	case reason != "":
		return nil, convert.Refuse(reason)
	}
	return j.d.answer(out), nil
}

func (d *Driver) setSick(sick bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.sick = sick
}

// healthy reports whether the engine can be used: after a failure, only once the self-test passes again.
func (d *Driver) healthy(ctx context.Context) bool {
	d.mu.Lock()
	sick := d.sick
	d.mu.Unlock()
	if !sick {
		return true
	}
	if _, err := d.selfTest(context.WithoutCancel(ctx)); err != nil {
		d.opts.Logger.Error("convert: the engine cannot work", "cause", err)
		return false
	}
	d.setSick(false)
	return true
}

// outputRoom is what the driver reads of a child besides twice text_bytes, which holds every answer within the port's rule.
const outputRoom = 64 << 10

// read starts a child on the open file and returns what it read and the walls the child said it has, or the reason of a file that it
// did not read. The error is the context's, when the caller is gone, or [errEngine].
func (d *Driver) read(ctx context.Context, file *os.File) (answer *convertv1alpha1.ConvertResponse, walls uint32, reason string, err error) {
	l := d.opts.Limits
	argv := d.opts.Child
	if len(argv) == 0 {
		argv = []string{"/proc/self/exe"}
	}
	cfg := childConfig{
		bounds:    confine.Bounds{Data: l.GetMemoryBytes(), CPU: uint64(d.opts.CPUTime / time.Second), Readable: d.opts.AllowReadableChild}, //nolint:gosec // positive
		textBytes: l.GetTextBytes(),
		// Nothing until the self-test at start has said what this host gives; from then on no child reads with less.
		walls: uint64(d.walls),
	}
	var said bytes.Buffer
	e, err := confine.Run(ctx, confine.Task{
		Argv: append(append(append([]string{}, argv...), childArg), cfg.args()...),
		File: file,
		Wall: time.Duration(l.GetWallMs()) * time.Millisecond, //nolint:gosec // at most a day
		Most: 2*l.GetTextBytes() + outputRoom, Orphans: d.orphans,
		Read: func(r io.Reader) (bool, error) {
			_, err := said.ReadFrom(r)
			return err == nil, err
		},
	})
	switch {
	case ctx.Err() != nil:
		return nil, 0, "", ctx.Err()
	case err != nil:
		return nil, 0, "", fmt.Errorf("%w: %w", errEngine, err)
	}
	out := said.Bytes()
	started := len(out) >= 2 && out[0] == ready
	switch {
	case e.TooSlow(d.opts.CPUTime):
		return nil, 0, convert.ReasonSlow, nil
	case e.Over:
		return nil, 0, convert.ReasonKilled, nil // a child that does not keep to its bound
	case e.Clean && started:
		answer = &convertv1alpha1.ConvertResponse{}
		if proto.Unmarshal(out[2:], answer) != nil {
			return nil, 0, convert.ReasonKilled, nil
		}
		return answer, uint32(out[1]), "", nil
	case e.Status.Signaled():
		return nil, 0, convert.ReasonKilled, nil
	}
	switch e.Status.ExitStatus() {
	case exitEncrypted:
		return nil, 0, convert.ReasonEncrypted, nil
	case exitBroken:
		return nil, 0, convert.ReasonBroken, nil
	case exitKind:
		return nil, 0, convert.ReasonKind, nil
	case exitBound:
		return nil, 0, convert.ReasonBound, nil
	case exitSetup:
		// Before it is ready a child has read nothing of the file, so what it says may go to the log.
		if !started {
			return nil, 0, "", fmt.Errorf("%w: the child is not ready: %q", errEngine, e.Said)
		}
	}
	// The Go runtime ends a program that gets no more memory with a word of its own.
	if s := string(e.Said); started && (strings.Contains(s, "out of memory") || strings.Contains(s, "cannot allocate memory")) {
		return nil, 0, convert.ReasonBound, nil
	}
	return nil, 0, convert.ReasonKilled, nil
}

// units are the units a child may name.
var units = map[string]bool{
	read.UnitBody: true, read.UnitHeader: true, read.UnitFooter: true, read.UnitNotes: true, read.UnitComments: true,
	read.UnitSheet: true, read.UnitSlide: true,
}

// answer makes the answer of what a child read, of which it trusts no more than the text: the pieces are made anew, cleaned and cut.
func (d *Driver) answer(out *convertv1alpha1.ConvertResponse) *convertv1alpha1.ConvertResponse {
	pieces := make([]*convertv1alpha1.Piece, 0, len(out.GetPieces()))
	for _, p := range out.GetPieces() {
		s := p.GetSection()
		if !units[s.GetUnit()] {
			continue
		}
		pieces = append(pieces, &convertv1alpha1.Piece{
			Text:  convert.Clean(p.GetText()),
			Place: &convertv1alpha1.Piece_Section{Section: &convertv1alpha1.Section{Unit: s.GetUnit(), Number: s.GetNumber(), Hidden: s.GetHidden()}},
		})
	}
	pieces, cut := convert.Cut(pieces, d.opts.Limits.GetTextBytes())
	return &convertv1alpha1.ConvertResponse{
		Pieces: pieces,
		Extent: &convertv1alpha1.Extent{TextCut: cut || out.GetExtent().GetTextCut(), TextUnread: out.GetExtent().GetTextUnread()},
		Engine: d.engine(),
		Build:  build,
	}
}

// selfTestWord is the text of the self-test file.
const selfTestWord = "atoom self test"

// selfTestFile is the file the driver reads to know that its children work: a text document with [selfTestWord].
func selfTestFile() ([]byte, error) {
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	for _, part := range [][2]string{
		{"mimetype", read.ODT},
		{"content.xml", `<office:document-content xmlns:office="urn:oasis:names:tc:opendocument:xmlns:office:1.0" ` +
			`xmlns:text="urn:oasis:names:tc:opendocument:xmlns:text:1.0"><office:body><office:text><text:p>` + selfTestWord +
			`</text:p></office:text></office:body></office:document-content>`},
	} {
		f, err := w.CreateHeader(&zip.FileHeader{Name: part[0], Method: zip.Store})
		if err != nil {
			return nil, err
		}
		if _, err := f.Write([]byte(part[1])); err != nil {
			return nil, err
		}
	}
	err := w.Close()
	return b.Bytes(), err
}

// selfTest reads the self-test file as any file is read, and returns the walls of its child.
func (d *Driver) selfTest(ctx context.Context) (uint32, error) {
	data, err := selfTestFile()
	if err != nil {
		return 0, err
	}
	file, err := confine.MemoryFile("office")
	if err != nil {
		return 0, fmt.Errorf("office: the self-test: %w", err)
	}
	defer func() { _ = file.Close() }()
	if _, err := file.Write(data); err != nil {
		return 0, fmt.Errorf("office: the self-test: %w", err)
	}
	res, walls, reason, err := d.read(ctx, file)
	if err != nil {
		return 0, fmt.Errorf("office: the self-test: %w", err)
	}
	if reason != "" || len(res.GetPieces()) != 1 || res.GetPieces()[0].GetText() != selfTestWord {
		return 0, fmt.Errorf("office: the self-test failed (%q)", reason)
	}
	return walls, nil
}
