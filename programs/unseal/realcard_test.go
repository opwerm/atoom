//go:build atoom_card && linux

package unseal

// The test against a REAL YubiKey, by hand or in .github/workflows/hardware.yaml, under the rules of key/yubikey (its realcard_test.go): it skips unless
// ATOOM_YUBIKEY_SERIAL names the card, and refuses to run in any other CI. The card must have the factory PIN and management key. It writes a key to slot 92.
//
//	cd programs/unseal
//	ATOOM_YUBIKEY_SERIAL=<serial> go test -tags atoom_card -count=1 -v -run 'TestRealCardOpens$' .

import (
	"os"
	"strconv"
	"testing"

	"atoom.id/key/yubikey"
)

func TestRealCardOpens(t *testing.T) {
	text := os.Getenv("ATOOM_YUBIKEY_SERIAL")
	if text == "" {
		t.Skip("ATOOM_YUBIKEY_SERIAL is not set: no real card is named")
	}
	if ci := os.Getenv("CI"); ci != "" && ci != "false" && ci != "0" &&
		(os.Getenv("ATOOM_YUBIKEY_HARDWARE_RUN") != "1" || os.Getenv("GITHUB_EVENT_NAME") != "workflow_dispatch") {
		t.Fatal("refused: CI is set; the tests against a real card are run by hand")
	}
	serial, err := strconv.ParseUint(text, 10, 32)
	if err != nil || serial == 0 {
		t.Fatal("ATOOM_YUBIKEY_SERIAL is not a serial number")
	}
	o, place := noTouch(uint32(serial))
	o.PortPath = os.Getenv("ATOOM_YUBIKEY_PORT")
	s, err := yubikey.New(o)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer func() { _ = s.Close() }()
	st, err := s.Unlocker().Status(ctx)
	if err != nil || !st.TriesKnown || st.TriesLeft < 2 {
		t.Fatalf("the card is not in factory state (%+v, %v): stop here", st, err)
	}
	opensWithACard(t, s, place, 20)
	speed(t, 128<<20)
}
