package nodump_test

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"syscall"
	"testing"

	"atoom.id/common/nodump"
	"atoom.id/common/place"
)

// The table of record 0085, section 3.
func TestJudge(t *testing.T) {
	for _, c := range []struct {
		err   error
		place place.Place
		allow bool
		ok    bool
		says  string
	}{
		{syscall.EPERM, place.Elsewhere, false, false, "seccomp"},
		{syscall.EPERM, place.Elsewhere, true, false, "seccomp"},
		{syscall.EPERM, place.LambdaFunction, false, false, "--" + nodump.AllowFlag},
		{syscall.EPERM, place.LambdaExtension, false, false, "--" + nodump.AllowFlag},
		{syscall.EPERM, place.LambdaFunction, true, true, ""},
		{syscall.EPERM, place.LambdaExtension, true, true, ""},
		{syscall.EINVAL, place.LambdaFunction, true, false, "prctl"},
	} {
		err := nodump.Options{Place: c.place, AllowMemoryReadBySameUser: c.allow}.Judge(fmt.Errorf("prctl: %w", c.err))
		if c.ok != (err == nil) || err != nil && (!errors.Is(err, c.err) || !strings.Contains(err.Error(), c.says)) {
			t.Errorf("%v at %v with the setting %v: %v", c.err, c.place, c.allow, err)
		}
	}
}

func TestTheFlag(t *testing.T) {
	var o nodump.Options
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
