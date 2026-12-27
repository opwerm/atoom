package yubikeypiv

import "atoom.id/key/releaser"

// PeerKeys and ErrUnlisted are those of key/releaser, under the names that this driver has had them.
type PeerKeys = releaser.PeerKeys

// ErrUnlisted is releaser.ErrUnlisted.
var ErrUnlisted = releaser.ErrUnlisted
