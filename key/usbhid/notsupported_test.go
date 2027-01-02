//go:build !(linux && !android && (amd64 || arm64))

package usbhid

import (
	"errors"
	"testing"
)

// On a system that is not Linux on amd64 or arm64 the package builds and every entry point returns ErrNotSupported.
func TestNotSupported(t *testing.T) {
	dir := t.TempDir()
	if _, err := Discover(dir, dir, Filter{}); !errors.Is(err, ErrNotSupported) {
		t.Errorf("Discover: %v", err)
	}
	if _, err := DiscoverHost(Filter{}); !errors.Is(err, ErrNotSupported) {
		t.Errorf("DiscoverHost: %v", err)
	}
	if _, err := (Candidate{NodePath: dir}).Open(); !errors.Is(err, ErrNotSupported) {
		t.Errorf("Candidate.Open: %v", err)
	}
}
