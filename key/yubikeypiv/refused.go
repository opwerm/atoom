package yubikeypiv

// A released PIN that the card refused stops the PIN release on this board until a person unlocks it (ADR 0006, "Touch and PIN").
// The stop is kept by key/releaser in the driver's state directory; the admin socket's Unlock removes it (admin.go).

// stoppedWarning is the journal line of this driver when it starts with the stop in place.
const stoppedWarning = "a released PIN was refused by the card before: no PIN release until the board is unlocked with sluis node unlock"
