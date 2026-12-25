package yubikey

import (
	"testing"
	"time"

	"atoom.id/key/pivattest/pivtest"
	"atoom.id/key/usbccid/ccid"
	"atoom.id/key/usbccid/usbccidtest"
)

// gateCard holds one command of the card until the test lets it go.
type gateCard struct {
	*pivtest.Card
	ins           byte
	on            bool
	reached, goOn chan struct{}
}

func (c *gateCard) Exchange(apdu []byte) ([]byte, time.Duration) {
	if c.on && len(apdu) > 1 && apdu[1] == c.ins {
		c.on = false
		close(c.reached)
		<-c.goOn
	}
	return c.Card.Exchange(apdu)
}

// claimAndPower is what the next user of the card does first: claim the CCID interface and power the card on.
func claimAndPower(t *testing.T, dev *usbccidtest.Device, clock *usbccidtest.Clock) error {
	t.Helper()
	port, err := dev.Open()
	if err != nil {
		t.Fatal(err)
	}
	r, err := ccid.Open(port, ccid.Options{Clock: clock, TransferTimeout: 20 * time.Second})
	if err != nil {
		_ = port.Close()
		return err
	}
	defer func() { _ = r.Close() }()
	_, err = r.PowerOn(DefaultExchangeTimeout)
	return err
}

// When Close returns, the USB interface is free: the same process claims it at once, with no retry. Close waits for the call that is on the
// card first.
func TestCloseReleasesTheInterfaceBeforeItReturns(t *testing.T) {
	w := newWorld(t)
	fc := w.addCard(pivtest.Options{}, attestAs{})
	gate := &gateCard{Card: fc.card, ins: 0x47, reached: make(chan struct{}), goOn: make(chan struct{})}
	fc.dev = usbccidtest.NewDevice(w.clock, gate, usbccidtest.Spec{VendorID: VendorYubico, ProductID: productYubiKey5})
	r := w.run(cardOptions())
	if err := claimAndPower(t, fc.dev, w.clock); err == nil {
		t.Fatal("the interface was free while the driver held the card")
	}
	gate.on = true
	made := make(chan error, 1)
	go func() {
		_, err := r.makeKey("root", factoryManagementKey)
		made <- err
	}()
	<-gate.reached
	closed := make(chan error, 1)
	go func() { closed <- r.s.Close() }()
	select {
	case err := <-closed:
		t.Fatalf("Close returned while a call was on the card: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(gate.goOn)
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	if err := claimAndPower(t, fc.dev, w.clock); err != nil {
		t.Fatalf("after Close: %v", err)
	}
	if err := <-made; err != nil {
		t.Fatalf("the call that was on the card: %v", err)
	}
	// A call after Close is refused and claims nothing.
	before := fc.dev.ClaimAttempts()
	if _, err := r.makeKey("root", factoryManagementKey); err == nil || fc.dev.ClaimAttempts() != before {
		t.Errorf("after Close: %v, %d claims", err, fc.dev.ClaimAttempts()-before)
	}
}
