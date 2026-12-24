package wrap_test

import (
	"bytes"
	"crypto/ecdh"
	"encoding/hex"
	"testing"

	"atoom.id/blocks/seal/internal/wrap"
)

// TestStoreKeyVector opens a wrap that sluis made for the data key of one of its KV stores: the store is the scope and the purpose is
// `secret`. The vector was made outside this repository, with the standard library alone. The keys in it protect nothing.
func TestStoreKeyVector(t *testing.T) {
	raw := func(s string) []byte {
		b, err := hex.DecodeString(s)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	priv, err := ecdh.P384().NewPrivateKey(raw("0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f202122232425262728292a2b2c2d2e2f30"))
	if err != nil {
		t.Fatal(err)
	}
	eph, err := wrap.ParsePublic(raw("04db89855d1980b2aacdec0752249bea9e0630c16b69c095f6c752b2547b520d8109511d908881491780594f03cfee8a0a8ca0eb1e634971e4c6fc551ca684edc32994c9068fc83964eb7ada3bbb9b1f2469d57da6460ba7462d4d3b9e9a4fe421"))
	if err != nil {
		t.Fatal(err)
	}
	secret, err := priv.ECDH(eph)
	if err != nil {
		t.Fatal(err)
	}
	wrapped := raw("519a5bf7f56fbe6ff6cdfa1c5a7ec93d1a41375f6098eb3d4b35e5a4237159687d0e382e9723fa6a")
	want := raw("c0c1c2c3c4c5c6c7c8c9cacbcccdcecfd0d1d2d3d4d5d6d7d8d9dadbdcdddedf")

	c := wrap.Context{Domain: "sluis-wrap-v1", Installation: "prod", Scope: "team", Purpose: "secret", Generation: 1, Recipient: "recipient-label-one"}
	got, err := wrap.Unwrap(c, secret, wrapped)
	if err != nil {
		t.Fatalf("the wrap of a store's key does not open: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Error("the wrap of a store's key opened to another key")
	}

	for name, other := range map[string]wrap.Context{
		"another store":                {Domain: c.Domain, Installation: c.Installation, Scope: "team2", Purpose: c.Purpose, Generation: 1, Recipient: c.Recipient},
		"another purpose":              {Domain: c.Domain, Installation: c.Installation, Scope: c.Scope, Purpose: "data", Generation: 1, Recipient: c.Recipient},
		"the store in the purpose":     {Domain: c.Domain, Installation: c.Installation, Scope: "-", Purpose: "secret/team", Generation: 1, Recipient: c.Recipient},
		"the installation's own scope": {Domain: c.Domain, Installation: c.Installation, Scope: "-", Purpose: c.Purpose, Generation: 1, Recipient: c.Recipient},
	} {
		if _, err := wrap.Unwrap(other, secret, wrapped); err == nil {
			t.Errorf("the wrap opened under %s", name)
		}
	}
}
