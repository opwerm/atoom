//go:build linux

package confine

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
	"unsafe"

	"golang.org/x/sys/unix"
)

// FileFD is the file descriptor on which a child of [Run] has its file.
const FileFD = 3

// WaitDelay is how long [Run] waits for a killed child to be gone.
const WaitDelay = 5 * time.Second

// DeathSignal says whether a process may ask for a signal at the death of its parent. AWS Lambda refuses every prctl, and a child that
// is started with the signal then does not start at all.
func DeathSignal() bool {
	var now int32
	return !errors.Is(unix.Prctl(unix.PR_GET_PDEATHSIG, uintptr(unsafe.Pointer(&now)), 0, 0, 0), unix.EPERM) //nolint:gosec // the call's argument
}

// MemoryFile is a file with no name that lies in memory: nothing is left of it, and no other process finds it by a path.
func MemoryFile(name string) (*os.File, error) {
	fd, err := unix.MemfdCreate(name, unix.MFD_CLOEXEC)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

// Command is the command of a child: argv with an empty environment, in / and in a process group of its own, which dies with the
// process that starts it, but where orphans says that the kernel does not allow that. The end of ctx kills the group.
func Command(ctx context.Context, argv []string, orphans bool) *exec.Cmd {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec // the host's own setting
	cmd.Env = []string{}
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	if orphans {
		// The child still ends at its own bounds of time, and Lambda ends the environment when the driver ends.
		cmd.SysProcAttr.Pdeathsig = 0
	}
	cmd.Cancel = func() error { return killGroup(cmd) }
	cmd.WaitDelay = WaitDelay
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

// head keeps the start of what is written to it.
type head struct{ b []byte }

func (h *head) Write(p []byte) (int, error) {
	h.b = append(h.b, p[:min(len(p), 512-len(h.b))]...)
	return len(p), nil
}

// Counted is what a child says, up to a bound.
type Counted struct {
	r    io.Reader
	n    uint64
	over bool
}

// Read reads at most the bytes that are left and notes when more were there.
func (c *Counted) Read(p []byte) (int, error) {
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

// Allow raises the bound by n bytes.
func (c *Counted) Allow(n uint64) { c.n += n }

// Task is one child's work on a file.
type Task struct {
	// Argv is the program and its arguments.
	Argv []string
	// File is the open file the child gets on [FileFD].
	File *os.File
	// Wall is the wall time after which the child's group is killed.
	Wall time.Duration
	// Most is the most bytes that are read from the child.
	Most uint64
	// Orphans is as for [Command].
	Orphans bool
	// Read reads what the child says on its standard output; its reader is a [*Counted]. ended says that the child said its last
	// word, and err that it broke the protocol.
	Read func(io.Reader) (ended bool, err error)
}

// End is how a child ended.
type End struct {
	// Over says that the child said more than is read.
	Over bool
	// Clean says that it left as a child does that has said all it has to say: status 0, its last word, no broken protocol.
	Clean bool
	// Expired says that the wall time ran out.
	Expired bool
	Status  syscall.WaitStatus
	// Used is the CPU time of the child.
	Used time.Duration
	// Said is the start of its standard error.
	Said []byte
}

// Run starts a child on the task's file, hands what it says to Read, and waits for it. The error is the context's, when the caller
// is gone, or says why a child could not be started or waited for.
func Run(ctx context.Context, t Task) (End, error) {
	cctx, cancel := context.WithTimeout(ctx, t.Wall)
	defer cancel()

	r, w, err := os.Pipe()
	if err != nil {
		return End{}, fmt.Errorf("a pipe: %w", err)
	}
	defer func() { _ = r.Close() }()

	// The signal that a child gets when its parent dies follows the thread that started it.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	cmd := Command(cctx, t.Argv, t.Orphans)
	cmd.Stdout = w
	cmd.ExtraFiles = []*os.File{t.File} // FileFD
	said := &head{}
	cmd.Stderr = said
	err = cmd.Start()
	_ = w.Close()
	if err != nil {
		if ctx.Err() != nil {
			return End{}, ctx.Err()
		}
		return End{}, fmt.Errorf("start a child: %w", err)
	}
	deadline, _ := cctx.Deadline()
	// Should anything outside the group hold the pipe, the driver stops reading.
	_ = r.SetReadDeadline(deadline.Add(WaitDelay))
	// A caller that goes away, or the wall time, kills the group, and the pipe ends.

	out := &Counted{r: r, n: t.Most}
	ended, protocol := t.Read(out)

	// A child that has said its last word leaves by itself: a kill now would make a good answer look like a child that was killed.
	// The wall time and a caller that goes away still end it.
	if ended && !out.over {
		exited(cmd.Process.Pid)
	}
	// Whatever is left of the group, before its leader is waited for and its number can be given again.
	_ = killGroup(cmd)
	waitErr := cmd.Wait()

	if ctx.Err() != nil {
		return End{}, ctx.Err()
	}
	state := cmd.ProcessState
	if state == nil {
		return End{}, fmt.Errorf("wait for a child: %w", waitErr)
	}
	status, ok := state.Sys().(syscall.WaitStatus)
	if !ok {
		return End{}, fmt.Errorf("wait for a child: %w", waitErr)
	}
	return End{
		Over:    out.over,
		Clean:   status.Exited() && status.ExitStatus() == 0 && waitErr == nil && protocol == nil && ended,
		Expired: errors.Is(cctx.Err(), context.DeadlineExceeded),
		Status:  status,
		Used:    state.UserTime() + state.SystemTime(),
		Said:    said.b,
	}, nil
}

// TooSlow says that a child ended for its time: at the wall time, or killed by the kernel at its CPU time cpu. The kernel's count and
// the one of the usage differ a little.
func (e End) TooSlow(cpu time.Duration) bool {
	if e.Expired {
		return true
	}
	return e.Status.Signaled() && (e.Status.Signal() == syscall.SIGKILL || e.Status.Signal() == unix.SIGXCPU) && e.Used >= cpu*9/10
}
