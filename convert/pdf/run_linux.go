//go:build linux

package pdf

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"atoom.id/convert"
	"atoom.id/convert/pdf/internal/child"
	"atoom.id/convert/pdf/internal/wire"
)

// The arguments that make this program a child ([RunChild]).
const (
	childArg   = "atoom-pdf-child"
	prepareArg = "atoom-pdf-prepare"
)

// RunChild does the work of a child when args, the arguments of the program without its name, say that it is one, and returns the
// exit status; else it returns false. A program that uses this package calls it before anything else.
func RunChild(args []string) (status int, is bool) {
	if len(args) == 0 {
		return 0, false
	}
	switch args[0] {
	case childArg:
		return child.Run(args[1:]), true
	case prepareArg:
		return child.Prepare(args[1:]), true
	}
	return 0, false
}

// waitDelay is how long the driver waits for a killed child to be gone.
const waitDelay = 5 * time.Second

// errEngine marks a failure that is the driver's or its engine's, not the file's.
var errEngine = errors.New("pdf: the engine cannot work")

// cannot is errEngine with what failed, for the log.
func cannot(what string, err error) error { return fmt.Errorf("%w: %s: %w", errEngine, what, err) }

// head keeps the start of what is written to it.
type head struct{ b []byte }

func (h *head) Write(p []byte) (int, error) {
	h.b = append(h.b, p[:min(len(p), 512-len(h.b))]...)
	return len(p), nil
}

// reasonRange is the reason of an outcome whose file does not have the pages that were asked for. It is no reason of the port: the
// call that asked says which field was wrong.
const reasonRange = "range"

// outcome is what a child did with a file.
type outcome struct {
	reason string // "" is an answer; else the reason of the refusal, or reasonRange

	pages []pageText
	// notes is what the annotations of the pages show.
	notes []pageText
	// textDone says that the text of every page that is read has arrived, noted that the annotations have too, and unfinished
	// that the child ended without finishing them.
	textDone, noted, unfinished bool
	// marked says that the marks have arrived whole, and toLook that the child still had drawings to look at after the notes.
	marked, toLook bool

	// picture and pictureText are the pages that are marked, and marksCut says that pages may be left out of them.
	picture, pictureText []uint32
	marksCut             bool

	total   uint32
	read    uint32
	textCut bool
	// textUnread says that the file holds, or may hold, text that is not read on purpose.
	textUnread bool
	// ready says that the child was about to look at the file, and confined how it had confined itself (wire.Ready).
	ready    bool
	confined uint32
}

type pageText struct {
	number uint32
	text   string
}

// command is the child's command with its arguments. A child has an empty environment, a process group of its own, and dies with
// the driver, but where the kernel does not allow that (Driver.orphans). with changes what a child that reads the text of a file is told.
func (d *Driver) command(ctx context.Context, verb, cache string, with ...func(*child.Config)) *exec.Cmd {
	argv := d.opts.Child
	if len(argv) == 0 {
		argv = []string{"/proc/self/exe"}
	}
	l := d.opts.Limits
	cfg := child.Config{
		Cache:     cache,
		ModuleMax: l.GetMemoryBytes() - goMemory,
		Bounds:    child.Bounds{Data: l.GetMemoryBytes(), CPU: uint64(d.opts.CPUTime / time.Second), Readable: d.opts.AllowReadableChild}, //nolint:gosec // positive
		Pages:     uint64(l.GetPages()),
		TextBytes: l.GetTextBytes(),
		// Below what the driver reads, so that a child that keeps to it is never cut off.
		OutputByte: d.opts.OutputBytes - outputRoom,
		// Nothing until the self-test at start has said what this host gives; from then on no child reads with less.
		Walls: uint64(d.confined),
		Wall:  time.Duration(l.GetWallMs()) * time.Millisecond, //nolint:gosec // at most a day
	}
	for _, change := range with {
		change(&cfg)
	}
	args := append(append(append([]string{}, argv[1:]...), verb), cfg.Args()...)
	cmd := exec.CommandContext(ctx, argv[0], args...) //nolint:gosec // the host's own setting
	cmd.Env = []string{}
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	if d.orphans {
		// The child still ends at its own bounds of time, and Lambda ends the environment when the driver ends.
		cmd.SysProcAttr.Pdeathsig = 0
	}
	cmd.Cancel = func() error { return killGroup(cmd) }
	cmd.WaitDelay = waitDelay
	return cmd
}

// killGroup kills the process group of a child that was started and not yet waited for.
func killGroup(cmd *exec.Cmd) error {
	err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	return err
}

// exited waits until the process has exited, and leaves it to be waited for.
func exited(pid int) {
	var info unix.Siginfo
	for errors.Is(unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil), unix.EINTR) {
	}
}

// counted reads at most n bytes and notes when more were there.
type counted struct {
	r    io.Reader
	n    uint64
	over bool
}

func (c *counted) Read(p []byte) (int, error) {
	if c.n == 0 {
		var one [1]byte
		if n, _ := c.r.Read(one[:]); n > 0 {
			c.over = true
		}
		return 0, io.EOF
	}
	p = p[:min(uint64(len(p)), c.n)]
	n, err := c.r.Read(p)
	c.n -= uint64(n) //nolint:gosec // at most len(p)
	return n, err
}

// task is one child's work on a file.
type task struct {
	wall, cpu time.Duration
	// most is the most bytes that are read from the child.
	most uint64
	with func(*child.Config)
	// read reads what the child says. ended says that it said its last word, and err that it broke the protocol.
	read func(io.Reader) (ended bool, err error)
}

// end is how a child ended.
type end struct {
	over  bool // the child said more than is read
	clean bool // it left as a child does that has said all it has to say
	// expired says that the wall time ran out.
	expired bool
	status  syscall.WaitStatus
	used    time.Duration // the CPU time of the child
	said    []byte        // the start of its standard error
}

// runChild starts a child on the open file, hands what it says to t.read, and waits for it. The error is the context's, when the
// caller is gone, or [errEngine].
func (d *Driver) runChild(ctx context.Context, file *os.File, t task) (end, error) {
	cctx, cancel := context.WithTimeout(ctx, t.wall)
	defer cancel()

	r, w, err := os.Pipe()
	if err != nil {
		return end{}, cannot("a pipe", err)
	}
	defer func() { _ = r.Close() }()

	// The signal that a child gets when its parent dies follows the thread that started it.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	dir := d.use()
	defer d.done(dir)
	cmd := d.command(cctx, childArg, dir.cache, t.with)
	cmd.Stdout = w
	cmd.ExtraFiles = []*os.File{file} // child.FileFD
	said := &head{}
	cmd.Stderr = said
	err = cmd.Start()
	_ = w.Close()
	if err != nil {
		if ctx.Err() != nil {
			return end{}, ctx.Err()
		}
		return end{}, cannot("start a child", err)
	}
	deadline, _ := cctx.Deadline()
	// Should anything outside the group hold the pipe, the driver stops reading.
	_ = r.SetReadDeadline(deadline.Add(waitDelay))
	// A caller that goes away, or the wall time, kills the group, and the pipe ends.

	out := &counted{r: r, n: t.most}
	ended, protocol := t.read(out)

	// A child that has said its last word leaves by itself: a kill now would make a good answer look like a child that was killed.
	// The wall time and a caller that goes away still end it.
	if ended && !out.over {
		exited(cmd.Process.Pid)
	}
	// Whatever is left of the group, before its leader is waited for and its number can be given again.
	_ = killGroup(cmd)
	waitErr := cmd.Wait()

	if ctx.Err() != nil {
		return end{}, ctx.Err()
	}
	state := cmd.ProcessState
	if state == nil {
		return end{}, cannot("wait for a child", waitErr)
	}
	status, ok := state.Sys().(syscall.WaitStatus)
	if !ok {
		return end{}, cannot("wait for a child", waitErr)
	}
	return end{
		over:    out.over,
		clean:   status.Exited() && status.ExitStatus() == wire.ExitOK && waitErr == nil && protocol == nil && ended,
		expired: errors.Is(cctx.Err(), context.DeadlineExceeded),
		status:  status,
		used:    state.UserTime() + state.SystemTime(),
		said:    said.b,
	}, nil
}

// failed is the reason of a child that gave no answer. ready says that it was about to look at the file, and cpu is its CPU time.
func (e end) failed(ready bool, cpu time.Duration) (string, error) {
	switch {
	case e.expired:
		return convert.ReasonSlow, nil
	case e.status.Signaled():
		// The kernel kills at the CPU limit; its count and the one of the usage differ a little.
		if (e.status.Signal() == syscall.SIGKILL || e.status.Signal() == unix.SIGXCPU) && e.used >= cpu*9/10 {
			return convert.ReasonSlow, nil
		}
		return convert.ReasonKilled, nil
	}
	switch e.status.ExitStatus() {
	case wire.ExitEncrypted:
		return convert.ReasonEncrypted, nil
	case wire.ExitBroken:
		return convert.ReasonBroken, nil
	case wire.ExitMemory:
		return convert.ReasonBound, nil
	case wire.ExitRange:
		return reasonRange, nil
	case wire.ExitSetup:
		// Before it is ready a child has read nothing of the file, so what it says may go to the log. After that, a child that says
		// this is one that does not do as the driver's own does.
		if !ready {
			return "", fmt.Errorf("%w: the child is not ready: %q", errEngine, e.said)
		}
	}
	return convert.ReasonKilled, nil
}

// maxMarkRecords are the marks that are read: each of the two lists holds at most one more than the port's most.
const maxMarkRecords = 2 * (convert.MaxMarkedPages + 1)

// marksRoom is what the driver reads besides OutputBytes, for the marks, so that they take no room of the text.
const marksRoom = (maxMarkRecords + 2) * 9 // the marks, MarksEnd and End

// convertFile starts a child on the open file that reads its text from the page first, from 1, and reads what it says. The error is
// the context's, when the caller is gone, or [errEngine]; everything that is the file's is in the outcome.
func (d *Driver) convertFile(ctx context.Context, file *os.File, first uint32) (outcome, error) {
	var res records
	e, err := d.runChild(ctx, file, task{
		wall: time.Duration(d.opts.Limits.GetWallMs()) * time.Millisecond, //nolint:gosec // at most a day
		cpu:  d.opts.CPUTime,
		most: d.opts.OutputBytes, // and marksRoom from the end of the notes on (records)
		with: func(c *child.Config) { c.First = uint64(first) },
		read: func(r io.Reader) (bool, error) {
			var err error
			res, err = d.records(r, max(first, 1))
			return res.ended, err
		},
	})
	if err != nil {
		return outcome{}, err
	}
	out := res.outcome
	if res.textDone && !res.noted {
		// However the child ended in the reading of the annotations, the text of the pages is the answer, and it says that there
		// may be more.
		out.textUnread, out.unfinished = true, true
	}
	if res.toLook && !res.ended {
		// The child ended before it had looked at every drawing: a text may be there that nobody read.
		out.textUnread, out.unfinished = true, true
	}
	out.marksCut = out.marksCut || !res.marked
	switch {
	case e.over:
		// The output limit: what arrived is kept, and marked.
		out.textCut = true
		return out, nil
	case e.clean:
		return out, nil
	case res.textDone:
		// The page text is complete. However the child ended afterwards (a trap, the memory, the CPU or the wall time), it is
		// the answer.
		out.textUnread = out.textUnread || !res.noted
		out.unfinished = out.unfinished || !res.noted
		return out, nil
	}
	reason, err := e.failed(res.ready, d.opts.CPUTime)
	return outcome{reason: reason}, err
}

type records struct {
	outcome
	ended bool
}

// records reads what a child writes that reads the text from the page first, and trusts none of it: the pages and then the notes
// come in order, within the file and the limit, and the marks name pages that were read, each once.
func (d *Driver) records(r io.Reader, first uint32) (res records, err error) {
	limit := d.opts.Limits.GetPages()
	header := false
	var last, noted uint32 // the last page of a Page and of a Note record
	marked := map[uint32]bool{}
	// read reports whether n pages from first are within the file and the limit.
	read := func(n uint32) bool {
		return uint64(n)+uint64(first)-1 <= uint64(res.total) && (limit == 0 || n <= limit)
	}
	within := func(page uint32) bool { return page >= first && read(page-first+1) }
	for {
		rec, err := wire.Read(r, int(d.opts.OutputBytes)) //nolint:gosec // at most 1 GiB
		switch {
		case errors.Is(err, io.EOF):
			return res, nil
		case errors.Is(err, io.ErrUnexpectedEOF) && rec.Kind != wire.Page && rec.Kind != wire.Note:
			return res, nil
		case err != nil && !errors.Is(err, io.ErrUnexpectedEOF):
			return res, err
		}
		switch {
		case rec.Kind == wire.Ready && !res.ready:
			res.ready, res.confined = true, rec.B
		case rec.Kind == wire.Header && res.ready && !header && (first == 1 || first <= rec.A):
			header = true
			res.total = rec.A
		case rec.Kind == wire.Page && header && !res.textDone && rec.A > last && within(rec.A):
			last = rec.A
			res.read = rec.A - first + 1
			res.pages = append(res.pages, pageText{number: rec.A, text: string(rec.Text)})
		case rec.Kind == wire.TextEnd && header && !res.textDone && read(rec.A) && (last == 0 || rec.A >= last-first+1):
			res.textDone = true
			res.read, res.textCut = rec.A, rec.B&wire.Cut != 0
		case rec.Kind == wire.Note && res.textDone && !res.noted && rec.A > noted && within(rec.A) && rec.A-first < res.read:
			if err != nil {
				return res, nil // a part of a note is left out
			}
			noted = rec.A
			res.notes = append(res.notes, pageText{number: rec.A, text: string(rec.Text)})
		case rec.Kind == wire.NotesEnd && res.textDone && !res.noted && rec.A == res.read:
			res.noted = true
			res.textCut, res.textUnread = rec.B&wire.Cut != 0, rec.B&wire.Unread != 0
			res.toLook = rec.B&wire.ToLook != 0
			// The marks take no room of the text: the output limit is that of what came before them.
			if c, ok := r.(*counted); ok {
				c.n += marksRoom
			}
		case rec.Kind == wire.Mark && res.noted && !res.marked && len(marked) < maxMarkRecords && within(rec.A) && rec.A-first < res.read &&
			!marked[rec.A] && (rec.B == wire.MarkPicture || rec.B == wire.MarkPictureText):
			marked[rec.A] = true
			if rec.B == wire.MarkPicture {
				res.picture = append(res.picture, rec.A)
			} else {
				res.pictureText = append(res.pictureText, rec.A)
			}
		case rec.Kind == wire.MarksEnd && res.noted && !res.marked && rec.A == res.read:
			res.marked = true
			res.marksCut = rec.B&wire.MarksCut != 0
		case rec.Kind == wire.End && res.marked && rec.A == res.read:
			res.ended = true
			res.textUnread = res.textUnread || rec.B&wire.Unread != 0 // what the child learnt after the notes
			// The end is the end: nothing that still holds the pipe is waited for.
			return res, nil
		default:
			return res, wire.ErrFormat
		}
		if err != nil {
			return res, nil // the part of a page that arrived
		}
	}
}

// drawnPage is what one page came out as: a picture, or blank, or why it failed.
type drawnPage struct {
	number        uint32
	png           []byte
	width, height uint32
	blank         bool
	failed        string // [convert.FailedPageLoad] or [convert.FailedPicture]
}

// drawing is what a child did that draws pages: the pages it covered, a first part of those asked, or why it gave none.
type drawing struct {
	reason string
	pages  []drawnPage
}

// drawFile starts a child on the open file that draws the pages asked at the side, and reads what it says.
func (d *Driver) drawFile(ctx context.Context, file *os.File, asked []uint32, side uint32) (drawing, error) {
	var (
		res   []drawnPage
		ready bool
	)
	cpu := (d.opts.DrawWall + time.Second - 1).Truncate(time.Second)
	e, err := d.runChild(ctx, file, task{
		wall: d.opts.DrawWall, cpu: cpu,
		most: d.opts.DrawBytes + outputRoom,
		with: func(c *child.Config) {
			c.Draw, c.Side, c.DrawBytes = asked, uint64(side), d.opts.DrawBytes
			c.Bounds.CPU = uint64(cpu / time.Second) //nolint:gosec // positive
			c.Wall = d.opts.DrawWall
		},
		read: func(r io.Reader) (ended bool, err error) {
			res, ready, ended, err = drawnRecords(r, asked, side, d.opts.DrawBytes)
			return ended, err
		},
	})
	if err != nil {
		return drawing{}, err
	}
	// The pages that arrived whole are the answer, however the child ended afterwards: the host asks for the rest.
	if len(res) > 0 {
		return drawing{pages: res}, nil
	}
	if e.clean || e.over {
		return drawing{reason: convert.ReasonKilled}, nil
	}
	reason, err := e.failed(ready, cpu)
	return drawing{reason: reason}, err
}

// drawnRecords reads what a child writes that draws the pages asked, and trusts none of it: each record is of the next page asked,
// a picture is a grey PNG no longer than side, and the pictures together hold at most most bytes.
func drawnRecords(r io.Reader, asked []uint32, side uint32, most uint64) (res []drawnPage, ready, ended bool, err error) {
	header := false
	var size uint64
	for {
		rec, err := wire.Read(r, int(most)) //nolint:gosec // at most 128 MiB
		switch {
		case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF): // a part of a picture is left out
			return res, ready, false, nil
		case err != nil:
			return res, ready, false, err
		}
		next := header && len(res) < len(asked) && rec.A == asked[min(len(res), len(asked)-1)]
		switch {
		case rec.Kind == wire.Ready && !ready:
			ready = true
		case rec.Kind == wire.Header && ready && !header && slices.Max(asked) <= rec.A:
			header = true
		case rec.Kind == wire.Picture && next:
			size += uint64(len(rec.Text))
			if size > most {
				return res, ready, false, wire.ErrFormat
			}
			width, height, ok := plainPNG(rec.Text, side)
			if !ok {
				res = append(res, drawnPage{number: rec.A, failed: convert.FailedPageLoad})
				continue
			}
			res = append(res, drawnPage{number: rec.A, png: rec.Text, width: width, height: height})
		case rec.Kind == wire.Blank && next:
			res = append(res, drawnPage{number: rec.A, blank: true})
		case rec.Kind == wire.Failed && next && (rec.B == wire.FailedLoad || rec.B == wire.FailedPicture):
			why := convert.FailedPageLoad
			if rec.B == wire.FailedPicture {
				why = convert.FailedPicture
			}
			res = append(res, drawnPage{number: rec.A, failed: why})
		case rec.Kind == wire.DrawEnd && header && len(res) > 0 && uint64(rec.A) == uint64(len(res)):
			return res, ready, true, nil
		default:
			return res, ready, false, wire.ErrFormat
		}
	}
}

// pngMagic begins every PNG.
const pngMagic = "\x89PNG\r\n\x1a\n"

// plainPNG reports whether data is a PNG of the one shape that the child writes, and nothing besides: an IHDR of 8 bit grey with
// no interlacing and sides of 1 to side, then IDAT chunks, then an empty IEND with nothing after it, every chunk whole and with its
// check sum. The pixels are not looked at.
func plainPNG(data []byte, side uint32) (width, height uint32, ok bool) {
	rest, found := bytes.CutPrefix(data, []byte(pngMagic))
	if !found {
		return 0, 0, false
	}
	for n := 0; ; n++ {
		if len(rest) < 12 {
			return 0, 0, false
		}
		size := binary.BigEndian.Uint32(rest)
		if uint64(size) > uint64(len(rest))-12 {
			return 0, 0, false
		}
		kind, body := string(rest[4:8]), rest[8:8+size]
		if crc32.ChecksumIEEE(rest[4:8+size]) != binary.BigEndian.Uint32(rest[8+size:]) {
			return 0, 0, false
		}
		rest = rest[12+size:]
		switch {
		case n == 0 && kind == "IHDR" && size == 13:
			width, height = binary.BigEndian.Uint32(body), binary.BigEndian.Uint32(body[4:])
			// Depth 8, colour type grey, and the one compression, filter and no interlace.
			if width < 1 || width > side || height < 1 || height > side || string(body[8:]) != "\x08\x00\x00\x00\x00" {
				return 0, 0, false
			}
		case n > 0 && kind == "IDAT":
		case n > 1 && kind == "IEND" && size == 0:
			return width, height, len(rest) == 0
		default:
			return 0, 0, false
		}
	}
}
