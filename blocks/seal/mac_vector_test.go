package seal

import (
	"encoding/hex"
	"testing"
	"time"
)

// The domain of a proven wrap goes into every stored wrap: this text is never edited, or no wrap of an earlier release opens.
func TestTheDefaultDomainOfProvenWraps(t *testing.T) {
	if o, _, _ := (Options{}).withDefaults(); o.ProvenWrapDomain != "atoom-wrap-v2" {
		t.Fatalf("the default is %q", o.ProvenWrapDomain)
	}
}

// What the block remembers of items that prove nothing is bounded: a full memory is emptied.
func TestTheMemoryOfUntrustedItemsIsBounded(t *testing.T) {
	now := time.Now()
	m, last := map[int]time.Time{}, now
	for i := range 3 * maxRemembered {
		prune(m, &last, now, time.Hour)
		m[i] = now.Add(time.Hour)
		if len(m) > maxRemembered {
			t.Fatalf("%d are remembered", len(m))
		}
	}
}

// The vector of a keyed hash, made apart from this code: the data key A0 A1 ... BF, HMAC-SHA384 over 00 05 "token" "the input". Callers
// keep such hashes and compare them later, so these octets are never edited.
func TestTheVectorOfAKeyedHash(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(0xA0 + i)
	}
	const want = "e5702af66f9934aa96b57eddd556e08fe0ddc198c42c18b3ae86076ab3d0fcd51f167f1f396d76c0516f9207ea30d29e"
	if got := hex.EncodeToString(macTag(key, "token", []byte("the input"))); got != want {
		t.Fatalf("the hash is %s, want %s", got, want)
	}
}
