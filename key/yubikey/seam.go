package yubikey

import (
	"errors"

	"atoom.id/key/usbccid"
	"atoom.id/key/yubikey/internal/seam"
)

// The test support of the module starts the driver over a simulated bus through the package seam, which only this module can import.
func init() {
	seam.Idle = func(service any) {
		if s, ok := service.(*Service); ok {
			s.expireIdle()
		}
	}
	seam.Start = func(options any, d seam.Deps) (any, error) {
		opts, ok := options.(Options)
		if !ok {
			return nil, errors.New("yubikey: the seam takes Options")
		}
		s, err := newService(opts, deps{bus: seamBus{d.Bus}, verifier: d.Verifier, clock: d.Clock, transfer: d.Transfer, now: d.Now})
		if err != nil {
			return nil, err
		}
		return s, nil
	}
}

// seamBus is a bus of the seam as the driver's bus.
type seamBus struct{ b seam.Bus }

func (b seamBus) candidates(portPath string) ([]usbccid.Candidate, error) {
	return b.b.Candidates(portPath)
}

func (b seamBus) open(c usbccid.Candidate) (usbccid.Port, error) { return b.b.Open(c) }
