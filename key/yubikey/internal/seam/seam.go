// Package seam is how a simulated bus gets under the driver: the package yubikey fills Start when it is loaded, and the test support of
// the module (yubikey/yubikeytest) calls it. It is internal, so that no program outside the module can start the driver over anything
// but the machine's own USB devices: yubikey.Options has no option for it.
package seam

import (
	"time"

	"atoom.id/key/pivattest"
	"atoom.id/key/usbccid"
	"atoom.id/key/usbccid/ccid"
)

// Bus is where the driver finds the candidates of its card and opens one.
type Bus interface {
	// Candidates lists the devices with a CCID interface, narrowed to a port path when one is given.
	Candidates(portPath string) ([]usbccid.Candidate, error)
	// Open opens one candidate.
	Open(c usbccid.Candidate) (usbccid.Port, error)
}

// Deps is what a test puts in the place of the machine: the bus, the attestation check and the clocks.
type Deps struct {
	Bus      Bus
	Verifier *pivattest.Verifier
	Clock    ccid.Clock       // the reader's
	Transfer time.Duration    // the reader's bound on one bulk transfer
	Now      func() time.Time // the driver's, for the idle time of a held PIN
}

// Idle runs what the idle timer of a *yubikey.Service runs: a simulated clock was moved, and the timer counts the real one.
var Idle func(service any)

// Start starts the driver over d. options is a yubikey.Options and the result a *yubikey.Service: they have no type here, since the
// package yubikey imports this one.
var Start func(options any, d Deps) (service any, err error)
