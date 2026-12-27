package harden

import (
	"errors"
	"flag"
	"io"
	"slices"
	"strings"
	"syscall"
	"testing"

	"atoom.id/common/place"
)

// refuseDumpable makes PR_SET_DUMPABLE answer err. The steps after it run in the test process, except the memory lock, which is replaced.
func refuseDumpable(t *testing.T, err error) {
	t.Helper()
	oldSet, oldLock := setDumpable, mlockall
	t.Cleanup(func() { setDumpable, mlockall = oldSet, oldLock })
	setDumpable = func() error { return err }
	mlockall = func(int) error { return nil }
}

// The table of record 0085, section 3.
func TestARefusedDumpableStep(t *testing.T) {
	for _, c := range []struct {
		name  string
		err   error
		place place.Place
		allow bool
		ok    bool
		says  string
	}{
		{"elsewhere", syscall.EPERM, place.Elsewhere, false, false, "seccomp"},
		{"elsewhere with the setting", syscall.EPERM, place.Elsewhere, true, false, "seccomp"},
		{"function without the setting", syscall.EPERM, place.LambdaFunction, false, false, "--" + AllowFlag},
		{"extension without the setting", syscall.EPERM, place.LambdaExtension, false, false, "--" + AllowFlag},
		{"function", syscall.EPERM, place.LambdaFunction, true, true, ""},
		{"extension", syscall.EPERM, place.LambdaExtension, true, true, ""},
		{"another error on Lambda", syscall.EINVAL, place.LambdaFunction, true, false, "PR_SET_DUMPABLE"},
	} {
		t.Run(c.name, func(t *testing.T) {
			refuseDumpable(t, c.err)
			r, err := ProcessWith(Options{Place: c.place, AllowMemoryReadBySameUser: c.allow})
			if !c.ok {
				var step *StepError
				if !errors.As(err, &step) || step.Step != StepDumpable || !errors.Is(err, c.err) || !strings.Contains(err.Error(), c.says) {
					t.Fatalf("%v, want a refusal of %s that says %q", err, StepDumpable, c.says)
				}
				if len(r.Missing) != 0 || len(r.Steps) != 0 {
					t.Fatalf("the report of a refusal at the first step: %+v", r)
				}
				return
			}
			if err != nil || !slices.Equal(r.Missing, []string{StepDumpable}) || len(r.Steps) != 3 || r.MemoryPath != MemoryMlocked {
				t.Fatalf("%+v, %v", r, err)
			}
			if s := r.String(); !strings.HasPrefix(s, "MISSING dumpable") || !strings.HasSuffix(s, "memory path: mlocked") {
				t.Fatalf("the report is %q", s)
			}
		})
	}
}

// The setting accepts one step and no other: a memory that can be swapped still ends the start.
func TestTheSettingAcceptsNoOtherStep(t *testing.T) {
	refuseDumpable(t, syscall.EPERM)
	mlockall = func(int) error { return syscall.EIO }
	r, err := ProcessWith(Options{Place: place.LambdaFunction, AllowMemoryReadBySameUser: true})
	var step *StepError
	if !errors.As(err, &step) || step.Step != StepMemoryLock || !slices.Equal(r.Missing, []string{StepDumpable}) {
		t.Fatalf("%+v, %v", r, err)
	}
}

func TestTheFlag(t *testing.T) {
	var o Options
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	o.Register(fs)
	if err := fs.Parse(nil); err != nil || o.AllowMemoryReadBySameUser {
		t.Fatalf("the default: %v, %v", o, err)
	}
	if err := fs.Parse([]string{"--allow-memory-read-by-same-user"}); err != nil || !o.AllowMemoryReadBySameUser {
		t.Fatalf("the flag: %v, %v", o, err)
	}
}
