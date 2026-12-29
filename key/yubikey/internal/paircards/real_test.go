//go:build atoom_card && linux

package paircards

import (
	"testing"

	"atoom.id/key/usbccid"
	"atoom.id/key/yubikey"
)

// TestCardPair is the run against one or two real YubiKeys, over USB.
func TestCardPair(t *testing.T) {
	cards, err := named()
	if err != nil {
		t.Fatal(err)
	}
	// Reads sysfs and opens nothing. Every port is looked at before any card is opened.
	starts := make([]starter, len(cards))
	for i, c := range cards {
		found, err := usbccid.DiscoverHost(usbccid.Filter{VendorID: 0x1050, PortPath: c.port})
		if err != nil {
			t.Fatal(err)
		}
		if len(found) != 1 || found[0].PortPath != c.port {
			t.Fatalf("card %s: %d YubiKeys in the named port, not one; nothing was opened", label(i), len(found))
		}
		starts[i] = yubikey.New
	}
	pairCards(t, starts, cards)
}
