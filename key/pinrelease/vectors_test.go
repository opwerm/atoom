package pinrelease

import (
	"bytes"
	"crypto/ecdh"
	"encoding/hex"
	"reflect"
	"testing"
)

// The fixed test vectors of the two texts and of the seal (record 0079, section 2; record 0080, section 4). Boards are updated one at a
// time, so what one release of this package writes, every other must read. THESE VECTORS ARE NEVER EDITED: a change that fails them is
// a change of the format, which needs a record of its own and a new set of vectors beside this one.
//
// TEST ONLY: the one-time key is the scalar of 48 octets 0x01, and the PIN is 123456. The releaser's key and the nonce of the seal are
// random by design, so the sealed PIN was made once and is opened here, not made again.
const (
	vectorOwnPublic = "0443e3af2a0db9086750976877650f426d2157a45e10de646ff857198b226df0d4b2243408e03ba711d9c34c51cb344413dd12e3cea20d5112f06b0831d2ea139ba34061f8310e9744fd18d915ef34f6f2c670e34c63eeb80bcc613ecb91f2c196"

	vectorRequest = "0000001461746f6f6d2d70696e2d72656c656173652d763100000006736974652d6100000007626f6172642d6100000024" +
		"30316131613636652d326130302d376162632d386465662d303132333435363738396162" +
		"000000610443e3af2a0db9086750976877650f426d2157a45e10de646ff857198b226df0d4b2243408e03ba711d9c34c51cb344413dd12e3cea20d5112f06b0831d2ea139ba34061f8310e9744fd18d915ef34f6f2c670e34c63eeb80bcc613ecb91f2c196"

	vectorRequestDigest = "b883c1cf2850e3ee6d70c417822a671417ebba5fab4985c747895411728ab1388c7fd23707ef63ef8dcea303dad12d47"

	vectorReleaserPublic = "0428ec323af35e0dad3dceffe271e4f6780c81a56906939b0a4533bca1faf80cab03a1f12d145ace375c112a69637e13a88962e8c70cb43020ca25e194dcd590ae52c48f6dd0a5ad11134b07b9b5063ac21daed592862b05fd3669208235acc0b1"

	vectorSealed = "22b462a224b68ebb4b15b55bf534a3f2d82fa4f3a013fcd4acf7431c86d9cf30efd5"

	vectorAnswer = "0000001b61746f6f6d2d70696e2d72656c656173652d616e737765722d763100000006736974652d6100000007626f6172642d6200000007626f6172642d6100000024" +
		"30316131613636652d326130302d376162632d386465662d303132333435363738396162" +
		"00000030" + vectorRequestDigest +
		"00000061" + vectorReleaserPublic +
		"00000022" + vectorSealed

	vectorAnswerDigest = "c6b952987cc5a279aadd16a1af3075ff219679dc4e4794e5754eaddfc3d80d23580c755735308f008279fd36b87aa46f"
)

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestTheVectorsOfTheTextsAndTheSeal(t *testing.T) {
	own, err := ecdh.P384().NewPrivateKey(bytes.Repeat([]byte{0x01}, 48))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(own.PublicKey().Bytes(), unhex(t, vectorOwnPublic)) {
		t.Fatal("the one-time key is not the vector's")
	}
	request := Request{Boundary: "site-a", Node: "board-a", ID: testID, Ephemeral: unhex(t, vectorOwnPublic)}
	answer := Answer{Boundary: "site-a", Releaser: "board-b", Requester: "board-a", ID: testID,
		RequestSHA384: unhex(t, vectorRequestDigest), Ephemeral: unhex(t, vectorReleaserPublic), Sealed: unhex(t, vectorSealed)}

	text, err := neutral.RequestText(request)
	if err != nil || !bytes.Equal(text, unhex(t, vectorRequest)) {
		t.Fatalf("the request text changed (%v): %x", err, text)
	}
	if got, err := neutral.ParseRequest(unhex(t, vectorRequest)); err != nil || !reflect.DeepEqual(got, request) {
		t.Fatalf("the request reads as %+v (%v)", got, err)
	}
	if !bytes.Equal(Digest(text), unhex(t, vectorRequestDigest)) {
		t.Fatal("the digest of the request changed")
	}

	at, err := neutral.AnswerText(answer)
	if err != nil || !bytes.Equal(at, unhex(t, vectorAnswer)) {
		t.Fatalf("the answer text changed (%v): %x", err, at)
	}
	if got, err := neutral.ParseAnswer(unhex(t, vectorAnswer)); err != nil || !reflect.DeepEqual(got, answer) {
		t.Fatalf("the answer reads as %+v (%v)", got, err)
	}
	if !bytes.Equal(Digest(at), unhex(t, vectorAnswerDigest)) {
		t.Fatal("the digest of the answer changed")
	}

	pin, err := neutral.Open(own, unhex(t, vectorRequest), unhex(t, vectorReleaserPublic), unhex(t, vectorSealed))
	if err != nil || string(pin) != "123456" {
		t.Fatalf("the sealed PIN of the vector does not open: %v", err)
	}
}
