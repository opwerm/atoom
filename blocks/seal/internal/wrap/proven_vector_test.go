package wrap_test

import (
	"bytes"
	"crypto/ecdh"
	"crypto/sha512"
	"encoding/binary"
	"testing"

	"atoom.id/blocks/seal/internal/wrap"
)

// The vector of a proven wrap is a released stored form: these octets are never edited, and every later version opens them. The
// recipient and the data key are those of vectorKeys; the maker is the scalar 31 32 ... 60. The keys are public and protect nothing.
var provenVectorContext = wrap.Context{Domain: "atoom-wrap-v2", Installation: "prod", Scope: "acme", Purpose: "data", Generation: 1, Recipient: "recipient-label-one"}

const (
	provenVectorMaker     = "maker-label-two"
	provenVectorEphemeral = "0488f66d9fba614fd8329c8036a1e6705264cc16d4aadb5691a6573350cdf7161989a70c956d8914dc302c084844e9b439b67c2282e0670cac8ee6ee9a16aa3ef638b26f7e71e3e71d4fffcffa1403a789864ab73c0db8b3ef65080995762169b6"
	provenVectorWrapped   = "458951fddfd862af1327db95674c66cc04f2856b44912dc6121a5fd1aaa2e7bf02cc5bb9ff015936"
)

func provenVectorParties(t *testing.T) (recipient, maker *ecdh.PrivateKey, p wrap.Parties) {
	t.Helper()
	recipient, _ = vectorKeys(t)
	scalar := make([]byte, 48)
	for i := range scalar {
		scalar[i] = byte(0x31 + i)
	}
	maker, err := ecdh.P384().NewPrivateKey(scalar)
	if err != nil {
		t.Fatal(err)
	}
	return recipient, maker, wrap.Parties{Maker: provenVectorMaker, MakerPublic: maker.PublicKey(), RecipientPublic: recipient.PublicKey()}
}

// The vector opens by the standards written out in vectors_test.go, and by the code; the code no longer opens it when one part differs.
func TestTheVectorOfAProvenWrap(t *testing.T) {
	recipient, maker, p := provenVectorParties(t)
	_, dk := vectorKeys(t)
	eph, wrapped := mustHex(t, provenVectorEphemeral), mustHex(t, provenVectorWrapped)
	point, err := ecdh.P384().NewPublicKey(eph)
	if err != nil {
		t.Fatal(err)
	}
	ze, err := recipient.ECDH(point)
	if err != nil {
		t.Fatal(err)
	}
	zs, err := recipient.ECDH(maker.PublicKey())
	if err != nil {
		t.Fatal(err)
	}

	text := info(provenVectorContext)
	for _, v := range [][]byte{[]byte(provenVectorMaker), eph, recipient.PublicKey().Bytes(), maker.PublicKey().Bytes()} {
		text = binary.BigEndian.AppendUint16(text, uint16(len(v))) //nolint:gosec // a short test string
		text = append(text, v...)
	}
	kek := hkdf(sha512.New384, append(bytes.Clone(ze), zs...), nil, text, 32)
	if got := aesUnwrap(t, kek, wrapped); !bytes.Equal(got, dk) {
		t.Fatalf("the vector, opened by hand, = %x, want the data key %x", got, dk)
	}
	got, err := wrap.OpenProven(provenVectorContext, p, eph, ze, zs, wrapped)
	if err != nil || !bytes.Equal(got, dk) {
		t.Fatalf("OpenProven of the vector = %x, %v", got, err)
	}

	other := provenVectorContext
	other.Generation = 2
	if _, err := wrap.OpenProven(other, p, eph, ze, zs, wrapped); err == nil {
		t.Error("the vector opened for another generation")
	}
	swapped := p
	swapped.MakerPublic = recipient.PublicKey()
	if _, err := wrap.OpenProven(provenVectorContext, swapped, eph, ze, zs, wrapped); err == nil {
		t.Error("the vector opened for another maker")
	}
}
