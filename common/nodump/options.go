package nodump

import (
	"errors"
	"flag"
	"fmt"
	"syscall"

	"atoom.id/common/place"
)

// AllowFlag is the name of the one setting of ProcessWith on a command line.
const AllowFlag = "allow-memory-read-by-same-user"

// Warning is what a program logs at start when the step is missing by the leave of its Options.
const Warning = "MISSING dumpable: AWS Lambda refuses to close the memory of this process, so every process of this user can read what it holds"

// Options say where the process runs and what the person who installed it accepts there (record 0085). The zero value accepts nothing.
type Options struct {
	// Place is what the main found (place.Here). It matters only together with the next member.
	Place place.Place
	// AllowMemoryReadBySameUser accepts that AWS Lambda refuses to close the memory of the process. Then every other process of the same
	// function, every extension included, can read what the process holds. It changes nothing in any other place, and nothing where
	// the step works.
	AllowMemoryReadBySameUser bool
}

// Register adds the setting to the flags of a command.
func (o *Options) Register(fs *flag.FlagSet) {
	fs.BoolVar(&o.AllowMemoryReadBySameUser, AllowFlag, false,
		"on AWS Lambda only: start although Lambda refuses to close the memory of this process, so that every extension of the function can read what it holds")
}

// Judge says what the error of prctl(PR_SET_DUMPABLE, 0) means here: nil when the process may go on without the step, else the error with
// what to do about it. Only EPERM, only on Lambda and only with the setting is accepted.
func (o Options) Judge(err error) error {
	switch {
	case !errors.Is(err, syscall.EPERM):
		return err
	case !o.Place.Lambda():
		return fmt.Errorf("%w: a system call filter (seccomp) of the container or the unit is the likely cause", err)
	case !o.AllowMemoryReadBySameUser:
		return fmt.Errorf("%w: AWS Lambda does not allow it, and without it every extension of this function can read what this process holds; --%s accepts that", err, AllowFlag)
	}
	return nil
}
