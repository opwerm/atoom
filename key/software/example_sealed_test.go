package software_test

import (
	"context"

	"atoom.id/key/purpose"
	"atoom.id/key/sealed"
	"atoom.id/key/software"
)

// A host that keeps its keys sealed opens them once, at its start (record 0092). It hardens its process first (common/harden).
func Example_sealedKeys() {
	ctx := context.Background()
	declaration := []purpose.Declaration{{Name: "wrap", Algorithm: purpose.ECDHP384, Operations: []purpose.Operation{purpose.Agree}}}
	opener, err := sealed.New(sealed.Options{Settings: "/etc/keys/sealed.json", Purposes: declaration, Identify: software.Identify})
	if err != nil {
		return // a setting or a sealed file is wrong: stop
	}
	opened, err := opener.Open(ctx) // waits while the key service is away; opener.State() is for the health page
	if err != nil {
		return // refused, or not the expected keys: stop
	}
	keys := map[string]software.Key{}
	for name, k := range opened {
		keys[name] = software.Key{Octets: k.Octets, KeyID: k.KeyID, RootVersion: k.RootVersion}
	}
	_, err = software.New(software.Options{Purposes: declaration, Keys: keys})
	opened.Clear()
	_ = err
}
