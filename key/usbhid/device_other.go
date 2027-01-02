//go:build !(linux && !android && (amd64 || arm64))

package usbhid

// Discover returns ErrNotSupported: there is no sysfs on this system.
func Discover(_, _ string, _ Filter) ([]Candidate, error) { return nil, ErrNotSupported }

// DiscoverHost returns ErrNotSupported.
func DiscoverHost(_ Filter) ([]Candidate, error) { return nil, ErrNotSupported }

// openCandidate returns ErrNotSupported.
func openCandidate(Candidate) (*Device, error) { return nil, ErrNotSupported }
