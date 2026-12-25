//go:build linux

package pdf

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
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

// outcome is what a child did with a file.
type outcome struct {
	reason string // "" is an answer; else the reason of the refusal

	pages []pageText
	// notes is what the annotations of the pages show.
	notes []pageText
	// textDone says that the text of every page that is read has arrived, and unfinished that the child then ended without
	// finishing its annotations.
	textDone, unfinished bool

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
// the driver.
func (d *Driver) command(ctx context.Context, verb, cache string) *exec.Cmd {
	argv := d.opts.Child
	if len(argv) == 0 {
		argv = []string{"/proc/self/exe"}
	}
	l := d.opts.Limits
	cfg := child.Config{
		Cache:     cache,
		ModuleMax: l.GetMemoryBytes() - goMemory,
		Bounds:    child.Bounds{Data: l.GetMemoryBytes(), CPU: uint64(d.opts.CPUTime / time.Second)}, //nolint:gosec // positive
		Pages:     uint64(l.GetPages()),
		TextBytes: l.GetTextBytes(),
		// Below what the driver reads, so that a child that keeps to it is never cut off.
		OutputByte: d.opts.OutputBytes - outputRoom,
		// Nothing until the self-test at start has said what this host gives; from then on no child reads with less.
		Walls: uint64(d.confined),
		Wall:  time.Duration(l.GetWallMs()) * time.Millisecond, //nolint:gosec // at most a day
	}
	args := append(append(append([]string{}, argv[1:]...), verb), cfg.Args()...)
	cmd := exec.CommandContext(ctx, argv[0], args...) //nolint:gosec // the host's own setting
	cmd.Env = []string{}
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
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

// convertFile starts a child on the open file and reads what it says. The error is the context's, when the caller is gone, or
// [errEngine]; everything that is the file's is in the outcome.
func (d *Driver) convertFile(ctx context.Context, file *os.File) (outcome, error) {
	wall := time.Duration(d.opts.Limits.GetWallMs()) * time.Millisecond //nolint:gosec // at most a day
	cctx, cancel := context.WithTimeout(ctx, wall)
	defer cancel()

	r, w, err := os.Pipe()
	if err != nil {
		return outcome{}, cannot("a pipe", err)
	}
	defer func() { _ = r.Close() }()

	// The signal that a child gets when its parent dies follows the thread that started it.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	dir := d.use()
	defer d.done(dir)
	cmd := d.command(cctx, childArg, dir.cache)
	cmd.Stdout = w
	cmd.ExtraFiles = []*os.File{file} // child.FileFD
	said := &head{}
	cmd.Stderr = said
	err = cmd.Start()
	_ = w.Close()
	if err != nil {
		if ctx.Err() != nil {
			return outcome{}, ctx.Err()
		}
		return outcome{}, cannot("start a child", err)
	}
	deadline, _ := cctx.Deadline()
	// Should anything outside the group hold the pipe, the driver stops reading.
	_ = r.SetReadDeadline(deadline.Add(waitDelay))
	// A caller that goes away, or the wall time, kills the group, and the pipe ends.

	out := &counted{r: r, n: d.opts.OutputBytes}
	res, protocol := d.records(out)

	// A child that has said its last word leaves by itself: a kill now would make a good answer look like a child that was killed.
	// The wall time and a caller that goes away still end it.
	if res.ended && !out.over {
		exited(cmd.Process.Pid)
	}
	// Whatever is left of the group, before its leader is waited for and its number can be given again.
	_ = killGroup(cmd)
	waitErr := cmd.Wait()

	if ctx.Err() != nil {
		return outcome{}, ctx.Err()
	}
	state := cmd.ProcessState
	if state == nil {
		return outcome{}, cannot("wait for a child", waitErr)
	}
	if out.over {
		// The output limit: what arrived is kept, and marked.
		res.textCut = true
		res.textUnread = res.textUnread || res.textDone && !res.ended
		return res.outcome, nil
	}
	status, ok := state.Sys().(syscall.WaitStatus)
	if !ok {
		return outcome{}, cannot("wait for a child", waitErr)
	}
	switch {
	case status.Exited() && status.ExitStatus() == wire.ExitOK && waitErr == nil && protocol == nil && res.ended:
		return res.outcome, nil
	case res.textDone:
		// The page text is complete. However the child ended in the reading of the annotations (a trap, the memory, the CPU or
		// the wall time), the text is the answer, and it says that there may be more.
		res.textUnread, res.unfinished = true, true
		return res.outcome, nil
	case errors.Is(cctx.Err(), context.DeadlineExceeded):
		return outcome{reason: convert.ReasonSlow}, nil
	case status.Signaled():
		used := state.UserTime() + state.SystemTime()
		// The kernel kills at the CPU limit; its count and the one of the usage differ a little.
		if (status.Signal() == syscall.SIGKILL || status.Signal() == unix.SIGXCPU) && used >= d.opts.CPUTime*9/10 {
			return outcome{reason: convert.ReasonSlow}, nil
		}
		return outcome{reason: convert.ReasonKilled}, nil
	}
	switch status.ExitStatus() {
	case wire.ExitEncrypted:
		return outcome{reason: convert.ReasonEncrypted}, nil
	case wire.ExitBroken:
		return outcome{reason: convert.ReasonBroken}, nil
	case wire.ExitMemory:
		return outcome{reason: convert.ReasonBound}, nil
	case wire.ExitSetup:
		// Before it is ready a child has read nothing of the file, so what it says may go to the log. After that, a child that says
		// this is one that does not do as the driver's own does.
		if !res.ready {
			return outcome{}, fmt.Errorf("%w: the child is not ready: %q", errEngine, said.b)
		}
	}
	return outcome{reason: convert.ReasonKilled}, nil
}

type records struct {
	outcome
	ended bool
}

// records reads what a child writes, and trusts none of it: the pages and then the notes come in order, within the file and the
// limit.
func (d *Driver) records(r io.Reader) (res records, err error) {
	limit := d.opts.Limits.GetPages()
	header := false
	var last, noted uint32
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
		case rec.Kind == wire.Header && res.ready && !header:
			header = true
			res.total = rec.A
		case rec.Kind == wire.Page && header && !res.textDone && rec.A > last && rec.A <= res.total && (limit == 0 || rec.A <= limit):
			last = rec.A
			res.read = rec.A
			res.pages = append(res.pages, pageText{number: rec.A, text: string(rec.Text)})
		case rec.Kind == wire.TextEnd && header && !res.textDone && rec.A >= last && rec.A <= res.total && (limit == 0 || rec.A <= limit):
			res.textDone = true
			res.read, res.textCut = rec.A, rec.B&wire.Cut != 0
		case rec.Kind == wire.Note && res.textDone && rec.A > noted && rec.A <= res.read:
			if err != nil {
				return res, nil // a part of a note is left out
			}
			noted = rec.A
			res.notes = append(res.notes, pageText{number: rec.A, text: string(rec.Text)})
		case rec.Kind == wire.End && res.textDone && rec.A == res.read:
			res.ended = true
			res.textCut, res.textUnread = rec.B&wire.Cut != 0, rec.B&wire.Unread != 0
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
