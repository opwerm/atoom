//go:build !linux

package main

import (
	"fmt"
	"io"
)

func child([]string) (int, bool) { return 0, false }

func serve(_ []string, stderr io.Writer) int {
	_, _ = fmt.Fprintln(stderr, "office: this driver runs on Linux only")
	return 1
}
