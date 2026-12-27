package yubikeypiv

import "testing"

// The refusal words of the PIN release calls are those of key/releaser, whose test holds them, and these, which the card and this
// driver give (atoom.key.pinrelease.v1alpha1, record 0080, section 6).
func TestTheCardsWordsOfThePINReleaseAreTheContracts(t *testing.T) {
	for have, want := range map[string]string{
		reasonLocked: "locked", reasonAbsent: "absent", reasonStore: "store", reasonCard: "card",
		reasonPIN: "pin", reasonBlocked: "pin_blocked", reasonRetries: "pin_retries", reasonMemory: "memory",
	} {
		if have != want {
			t.Errorf("a reason is %q, want %q", have, want)
		}
	}
}
