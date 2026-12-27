package pdf

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"google.golang.org/protobuf/proto"

	"atoom.id/convert"
	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
)

// The defaults that are not in [DefaultLimits].
const (
	DefaultCPUTime     = 15 * time.Second
	DefaultOutputBytes = 1 << 20
	DefaultService     = "local"
)

// Of the memory of a child (memory_bytes), goMemory is for the Go program and the rest for the WebAssembly module, which holds the
// file and what PDFium makes of it.
const (
	goMemory = 144 << 20
	// MinMemoryBytes is the least memory_bytes: room for the Go program and 64 MiB for the module.
	MinMemoryBytes = goMemory + 64<<20
	// maxMemoryBytes keeps the module below the 4 GiB that 32 bit WebAssembly can address.
	maxMemoryBytes = goMemory + 3<<30
)

// outputRoom is what output_bytes holds besides the text: the records around it.
const outputRoom = 64 << 10

// The settings of Draw (record 0075).
const (
	DefaultDrawPages        = 32
	DefaultDrawBytes uint64 = 32 << 20
	DefaultDrawWall         = 2 * time.Minute
	// MinDrawBytes holds any one picture: grey, of the largest side, and incompressible.
	MinDrawBytes uint64 = 17 << 20
	// DefaultMaxSide is the most pixels of the longer side of a picture, and drawnSide what a host that names none gets.
	DefaultMaxSide = convert.MaxDrawSide
	drawnSide      = 2048
)

// DefaultLimits are the limits of the record's mail column.
func DefaultLimits() *convertv1alpha1.Limits {
	return &convertv1alpha1.Limits{
		InputBytes: 25 << 20, Pages: 30, TextBytes: 256 << 10, WallMs: 20_000, Concurrency: 2, MemoryBytes: 400 << 20,
	}
}

// Options are the settings of a driver.
type Options struct {
	// Limits are the limits of the port; nil is [DefaultLimits]. input_bytes, concurrency, text_bytes, wall_ms and memory_bytes
	// must be set; pages 0 reads every page.
	Limits *convertv1alpha1.Limits
	// CPUTime is the most CPU time of a child, in whole seconds; 0 is [DefaultCPUTime].
	CPUTime time.Duration
	// OutputBytes is the most the driver reads from a child; 0 is [DefaultOutputBytes], or twice text_bytes where that is more.
	OutputBytes uint64
	// DrawPages is the most pages of one call of Draw, DrawBytes the most bytes of pictures of one answer, and DrawWall the
	// longest one such call may take, with as much CPU time. MaxSide is the longest side of a picture. 0 is the default of each.
	DrawPages uint32
	DrawBytes uint64
	DrawWall  time.Duration
	MaxSide   uint32
	// Scratch is the directory under which the driver keeps the compiled PDFium; "" is the temporary directory of the system. It
	// must be on a file system that the driver can write and that holds programs' data only.
	Scratch string
	// Service says where the engine runs, as the host names it; "" is [DefaultService].
	Service string
	// AllowUnconfined lets the driver start on a host that gives neither Landlock nor seccomp to a process. A child is then bounded
	// by its limits and by WebAssembly alone. Without it, New fails there.
	AllowUnconfined bool
	// AllowReadableChild lets a child go on where the kernel does not let it close its memory to the other processes of its user, and lets
	// it start where the kernel does not let it ask to die with the driver. A host
	// sets it only when the kernel refused the host the same, and the person who installed it accepts that (AWS Lambda, record 0085).
	AllowReadableChild bool
	// Child is the command that starts a child: the program and its first arguments. Nil is this program again, with the argument
	// that [RunChild] knows.
	Child []string
	// Logger gets one line for each file: the outcome, the size and the time. Never a text, a name or a digest. Nil is
	// slog.Default().
	Logger *slog.Logger
}

func (o Options) withDefaults() (Options, error) {
	if o.Limits == nil {
		o.Limits = DefaultLimits()
	}
	o.Limits = proto.CloneOf(o.Limits)
	l := o.Limits
	switch {
	case l.GetWallMs() == 0 || l.GetWallMs() > uint64(24*time.Hour/time.Millisecond):
		return o, errors.New("pdf: wall_ms must be above 0 and at most a day")
	case l.GetMemoryBytes() < MinMemoryBytes || l.GetMemoryBytes() > maxMemoryBytes:
		return o, fmt.Errorf("pdf: memory_bytes must be %d to %d", MinMemoryBytes, uint64(maxMemoryBytes))
	}
	if o.CPUTime == 0 {
		o.CPUTime = DefaultCPUTime
	}
	if o.CPUTime < time.Second || o.CPUTime%time.Second != 0 {
		return o, errors.New("pdf: the CPU time is whole seconds, at least one")
	}
	if o.OutputBytes == 0 {
		o.OutputBytes = max(DefaultOutputBytes, 2*l.GetTextBytes())
	}
	if o.OutputBytes < l.GetTextBytes()+2*outputRoom || o.OutputBytes > 1<<30 {
		return o, errors.New("pdf: output_bytes must hold text_bytes and 128 KiB more, and be at most 1 GiB")
	}
	if o.DrawPages == 0 {
		o.DrawPages = DefaultDrawPages
	}
	if o.DrawBytes == 0 {
		o.DrawBytes = DefaultDrawBytes
	}
	if o.DrawWall == 0 {
		o.DrawWall = DefaultDrawWall
	}
	if o.MaxSide == 0 {
		o.MaxSide = DefaultMaxSide
	}
	switch {
	case o.DrawPages > convert.MaxDrawPages:
		return o, fmt.Errorf("pdf: draw_pages must be at most %d", convert.MaxDrawPages)
	case o.DrawBytes < MinDrawBytes || o.DrawBytes > convert.MaxDrawBytes:
		return o, fmt.Errorf("pdf: draw_bytes must be %d to %d", MinDrawBytes, convert.MaxDrawBytes)
	case o.DrawWall < time.Second || o.DrawWall > 24*time.Hour:
		return o, errors.New("pdf: draw_wall must be a second to a day")
	case o.MaxSide > convert.MaxDrawSide:
		return o, fmt.Errorf("pdf: max_side must be at most %d", convert.MaxDrawSide)
	}
	if o.Scratch == "" {
		o.Scratch = os.TempDir()
	}
	if o.Service == "" {
		o.Service = DefaultService
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return o, nil
}
