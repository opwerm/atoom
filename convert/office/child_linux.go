//go:build linux

package office

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"

	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"

	"atoom.id/convert/confine"
	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
	"atoom.id/convert/office/internal/read"
)

// childArg is the argument that makes this program a child ([RunChild]).
const childArg = "atoom-office-child"

// ready begins what a child writes, before it has looked at the file; the byte after it says which walls hold. What follows is the
// answer, a ConvertResponse of the pieces and the marks.
const ready = 'R'

// The exit statuses of a child, besides 0 for an answer. Every other status and every signal say that it was killed or crashed.
const (
	exitEncrypted = 10
	exitBroken    = 11
	exitSetup     = 12
	exitKind      = 13
	exitBound     = 14
)

// childConfig is what the driver tells a child, as arguments: its environment is empty.
type childConfig struct {
	bounds    confine.Bounds
	textBytes uint64
	walls     uint64 // the walls without which the child does not read the file
}

func (c childConfig) args() []string {
	return []string{
		"--data-memory", strconv.FormatUint(c.bounds.Data, 10), "--cpu", strconv.FormatUint(c.bounds.CPU, 10),
		"--readable=" + strconv.FormatBool(c.bounds.Readable), "--text-bytes", strconv.FormatUint(c.textBytes, 10),
		"--walls", strconv.FormatUint(c.walls, 10),
	}
}

func parseChild(args []string) (childConfig, error) {
	var c childConfig
	fs := flag.NewFlagSet("child", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Uint64Var(&c.bounds.Data, "data-memory", 0, "")
	fs.Uint64Var(&c.bounds.CPU, "cpu", 0, "")
	fs.BoolVar(&c.bounds.Readable, "readable", false, "")
	fs.Uint64Var(&c.textBytes, "text-bytes", 0, "")
	fs.Uint64Var(&c.walls, "walls", 0, "")
	if err := fs.Parse(args); err != nil {
		return c, err
	}
	if c.textBytes == 0 || fs.NArg() != 0 {
		return c, errors.New("child: wrong arguments")
	}
	return c, nil
}

// RunChild does the work of a child when args, the arguments of the program without its name, say that it is one, and returns the
// exit status; else it returns false. A program that uses this package calls it before anything else.
func RunChild(args []string) (status int, is bool) {
	if len(args) == 0 || args[0] != childArg {
		return 0, false
	}
	return runChild(args[1:]), true
}

// setup says on the standard error why the child could not be made ready, for the driver's log. It is called before the file is
// read, so that nothing of a file can be in what it says.
func setup(stage string, err error) int {
	_, _ = fmt.Fprintf(os.Stderr, "%s: %v\n", stage, err)
	return exitSetup
}

// runChild reads the file on [confine.FileFD] and writes its text to standard output, and nothing about it anywhere else.
func runChild(args []string) int {
	c, err := parseChild(args)
	if err != nil {
		return setup("arguments", err)
	}
	if err := confine.Confine(c.bounds); err != nil {
		return setup("limits", err)
	}
	// Nothing of the file system is read after this: the file is open already.
	walls, err := confine.Lock("")
	if err != nil {
		return setup("Landlock", err)
	}
	if missing := c.walls &^ uint64(walls); missing != 0 {
		return setup("walls", fmt.Errorf("the driver's children had walls %d at start, this one has %d", c.walls, walls))
	}
	if _, err := os.Stdout.Write([]byte{ready, byte(walls)}); err != nil { //nolint:gosec // two bits
		return exitSetup
	}
	// The file is mapped, so that it takes no memory of the Go heap.
	var st unix.Stat_t
	if err := unix.Fstat(confine.FileFD, &st); err != nil || st.Size <= 0 {
		return exitSetup
	}
	data, err := unix.Mmap(confine.FileFD, 0, int(st.Size), unix.PROT_READ, unix.MAP_PRIVATE)
	if err != nil {
		return exitSetup
	}
	limits := read.DefaultLimits()
	limits.TextBytes = c.textBytes
	res, err := read.File(data, limits)
	switch {
	case errors.Is(err, read.ErrKind):
		return exitKind
	case errors.Is(err, read.ErrEncrypted):
		return exitEncrypted
	case errors.Is(err, read.ErrBound):
		return exitBound
	case err != nil:
		return exitBroken
	}
	out, err := proto.Marshal(&convertv1alpha1.ConvertResponse{
		Pieces: res.Pieces,
		Extent: &convertv1alpha1.Extent{TextCut: res.Cut, TextUnread: res.Unread},
	})
	if err != nil {
		return exitSetup
	}
	if _, err := os.Stdout.Write(out); err != nil {
		return exitSetup
	}
	return 0
}
