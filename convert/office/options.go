package office

import (
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"time"

	"google.golang.org/protobuf/proto"

	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
)

// The defaults that are not in [DefaultLimits].
const (
	DefaultCPUTime = 15 * time.Second
	DefaultService = "local"
)

// The bounds of memory_bytes. A child holds some 76 MiB of data memory before it looks at a file (on 64 bits: the Go runtime's map
// of its heap and a buffer of Go's cryptography, 32 MiB each and never touched, and the program). RLIMIT_DATA counts them, and a
// limit below them lets the child take no more memory at all: it then fails or not by chance.
const (
	MinMemoryBytes = 128 << 20
	maxMemoryBytes = 3 << 30
)

// The engine of the driver: its own reader over Go's standard library, whose version is part of the build.
const (
	engineName = "atoom-office"
	// rulesVersion is the version of the reader's rules: raise it when a file can give another text, another refusal or another
	// mark than before.
	rulesVersion = "1"
)

// engineVersion is the version of Go, whose zip and XML readers do the reading.
func engineVersion() string { return runtime.Version() }

var build = engineName + " " + runtime.Version() + " rules/" + rulesVersion

// DefaultLimits are the limits of a driver with no setting. pages does not apply: a file is read whole, up to text_bytes.
func DefaultLimits() *convertv1alpha1.Limits {
	return &convertv1alpha1.Limits{
		InputBytes: 25 << 20, TextBytes: 256 << 10, WallMs: 20_000, Concurrency: 2, MemoryBytes: 400 << 20,
	}
}

// Options are the settings of a driver.
type Options struct {
	// Limits are the limits of the port; nil is [DefaultLimits]. input_bytes, concurrency, text_bytes, wall_ms and memory_bytes
	// must be set, and pages is 0.
	Limits *convertv1alpha1.Limits
	// CPUTime is the most CPU time of a child, in whole seconds; 0 is [DefaultCPUTime].
	CPUTime time.Duration
	// Service says where the engine runs, as the host names it; "" is [DefaultService].
	Service string
	// AllowUnconfined lets the driver start on a host that gives neither Landlock nor seccomp to a process. A child is then bounded
	// by its limits alone. Without it, New fails there.
	AllowUnconfined bool
	// AllowReadableChild lets a child go on where the kernel does not let it close its memory to the other processes of its user,
	// and lets it start where the kernel does not let it ask to die with the driver. A host sets it only when the kernel refused the
	// host the same, and the person who installed it accepts that (AWS Lambda, record 0085).
	AllowReadableChild bool
	// Child is the command that starts a child: the program and its first arguments. Nil is this program again, with the argument
	// that RunChild knows.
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
	case l.GetPages() != 0:
		return o, errors.New("office: there is no page limit: pages is 0")
	case l.GetWallMs() == 0 || l.GetWallMs() > uint64(24*time.Hour/time.Millisecond):
		return o, errors.New("office: wall_ms must be above 0 and at most a day")
	case l.GetMemoryBytes() < MinMemoryBytes || l.GetMemoryBytes() > maxMemoryBytes:
		return o, fmt.Errorf("office: memory_bytes must be %d to %d", MinMemoryBytes, uint64(maxMemoryBytes))
	}
	if o.CPUTime == 0 {
		o.CPUTime = DefaultCPUTime
	}
	if o.CPUTime < time.Second || o.CPUTime%time.Second != 0 {
		return o, errors.New("office: the CPU time is whole seconds, at least one")
	}
	if o.Service == "" {
		o.Service = DefaultService
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return o, nil
}
