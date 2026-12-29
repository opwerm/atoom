package token

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	tokenv1alpha1 "atoom.id/blocks/token/gen/atoom/token/v1alpha1"
)

// TestTheProofCoversEveryFieldOfAnEntry: a field that is added to RingKey without a place in the proof would not be covered. Of a wrapped pair that is not revoked the proof leaves out what changes in its life (and the public key, which the kid
// commits to: kidIsKey).
func TestTheProofCoversEveryFieldOfAnEntry(t *testing.T) {
	b := &Block{opts: Options{Installation: "i"}}
	p := Purpose{Name: "p"}
	lives := map[string]bool{
		"key_id": true, "spki_der": true, "node": true, "slot": true, "state": true, "added_unix_ms": true, "state_since_unix_ms": true,
		"confirmed_unix_ms": true, "not_before_unix_ms": true, "wrapped_blob": true,
	}
	for name, base := range map[string]*tokenv1alpha1.RingKey{
		"a slot key":     {Source: tokenv1alpha1.KeySource_KEY_SOURCE_SLOT},
		"a wrapped pair": {Source: tokenv1alpha1.KeySource_KEY_SOURCE_WRAPPED_PAIR},
	} {
		fields := base.ProtoReflect().Descriptor().Fields()
		for i := range fields.Len() {
			f := fields.Get(i)
			if f.Name() == "proof" {
				continue
			}
			changed, ok := proto.Clone(base).(*tokenv1alpha1.RingKey)
			if !ok {
				t.Fatal("a clone of another type")
			}
			m := changed.ProtoReflect()
			switch f.Kind() {
			case protoreflect.StringKind:
				m.Set(f, protoreflect.ValueOfString("x"))
			case protoreflect.BytesKind:
				m.Set(f, protoreflect.ValueOfBytes([]byte("x")))
			case protoreflect.EnumKind:
				n := m.Get(f).Enum() + 1
				m.Set(f, protoreflect.ValueOfEnum(n))
			case protoreflect.Int64Kind:
				m.Set(f, protoreflect.ValueOfInt64(7))
			case protoreflect.Uint64Kind:
				m.Set(f, protoreflect.ValueOfUint64(7))
			default:
				t.Fatalf("%s: a field of the kind %s: teach this test and proofInput", f.Name(), f.Kind())
			}
			same := bytes.Equal(b.proofInput(p, 3600, base), b.proofInput(p, 3600, changed))
			// A change of the source can turn a pair into another form of entry, which is a change of the input too.
			out := isWrapped(base) && lives[string(f.Name())]
			if same != out {
				t.Errorf("%s, %s: the input of the proof unchanged = %v, want %v", name, f.Name(), same, out)
			}
		}
	}
	// The installation, the ring's prefix and the purpose are part of it.
	k := &tokenv1alpha1.RingKey{Kid: "k"}
	for what, other := range map[string][]byte{
		"installation": (&Block{opts: Options{Installation: "j"}}).proofInput(p, 0, k),
		"prefix":       (&Block{opts: Options{Installation: "i", RingPrefix: "x/"}}).proofInput(p, 0, k),
		"purpose":      b.proofInput(Purpose{Name: "q"}, 0, k),
	} {
		if bytes.Equal(b.proofInput(p, 0, k), other) {
			t.Errorf("another %s, the same input", what)
		}
	}
}

// The interval numbers the generations, so it is part of the proof of a pair, live or revoked, and of no other entry.
func TestTheProofOfAPairCoversTheInterval(t *testing.T) {
	b := &Block{opts: Options{Installation: "i"}}
	p := Purpose{Name: "p"}
	pair := tokenv1alpha1.KeySource_KEY_SOURCE_WRAPPED_PAIR
	for name, c := range map[string]struct {
		k    *tokenv1alpha1.RingKey
		same bool
	}{
		"a pair":         {k: &tokenv1alpha1.RingKey{Source: pair, State: stateActive}},
		"a revoked pair": {k: &tokenv1alpha1.RingKey{Source: pair, State: stateRevoked}},
		"a slot key":     {k: &tokenv1alpha1.RingKey{State: stateActive}, same: true},
	} {
		if got := bytes.Equal(b.proofInput(p, 3600, c.k), b.proofInput(p, 86400, c.k)); got != c.same {
			t.Errorf("%s: the same input for two intervals = %v", name, got)
		}
	}
}

// The vectors of what a proof is made of. Proofs are kept in the store: after a release these texts are never edited, because a change
// of the label, the scope or the order of the fields voids every proof, those of revocations included.
func TestTheVectorsOfAProof(t *testing.T) {
	b := &Block{opts: Options{Installation: "prod"}}
	p := Purpose{Name: "access"}
	slot := &tokenv1alpha1.RingKey{
		Kid: "kid-1", KeyId: "key-1", Algorithm: "ES384", SpkiDer: []byte{1, 2, 3}, Node: "node-a", Slot: "access", State: stateActive,
		AddedUnixMs: 4, StateSinceUnixMs: 5, ConfirmedUnixMs: 6, NotBeforeUnixMs: 7,
	}
	pair := &tokenv1alpha1.RingKey{Kid: "kid-2", Algorithm: "ES256", Source: tokenv1alpha1.KeySource_KEY_SOURCE_WRAPPED_PAIR, Generation: 20816, State: stateActive}
	revoked := &tokenv1alpha1.RingKey{Kid: "kid-2", Algorithm: "ES256", Source: tokenv1alpha1.KeySource_KEY_SOURCE_WRAPPED_PAIR, Generation: 20816, State: stateRevoked}
	// Each field after the four octets of its length, written by hand.
	field := func(v string) string {
		return fmt.Sprintf("%08x", len(v)) + hex.EncodeToString([]byte(v))
	}
	number := func(v string) string { return "00000008" + strings.Repeat("0", 16-len(v)) + v }
	head := field("prod") + field("token-ring/") + field("access")
	for name, c := range map[string]struct{ got, want string }{
		"label": {entryLabel, "atoom-token-ring-entry-v1"},
		"slot key": {hex.EncodeToString(b.proofInput(p, 86400, slot)), head + field("entry") + field("kid-1") + field("ES384") + number("0") + number("0") +
			field("key-1") + "00000003010203" + field("node-a") + field("access") + number("2") + number("4") + number("5") + number("6") + number("7") + field("")},
		"pair":                                 {hex.EncodeToString(b.proofInput(p, 86400, pair)), head + field("pair") + field("kid-2") + field("ES256") + number("2") + number("5150") + number("15180")},
		"revoked pair":                         {hex.EncodeToString(b.proofInput(p, 86400, revoked)), head + field("revoked-pair") + field("kid-2") + field("ES256") + number("2") + number("5150") + number("15180")},
		"scope":                                {Options{}.ProofScope("access"), "ring-xgfjuiw4eoyaaysbfk6g6r35f2"},
		"scope of an installation":             {Options{Installation: "prod"}.ProofScope("access"), "ring-4uuxyrxmcjrloxb2ogesxuae4i"},
		"scope of a tenant and another prefix": {Options{Installation: "prod", EntryScope: "acme", RingPrefix: "rings/"}.ProofScope("access"), "acme.ring-azvysuww6idw4mgpg4fefwb3kw"},
	} {
		if c.got != c.want {
			t.Errorf("%s: %s, want %s", name, c.got, c.want)
		}
	}
}

// What an entry that was read may hold is bounded: a proof of any other length than a keyed hash is none, and a blob ends at maxBlob.
func TestWhatAnEntryMayHoldIsBounded(t *testing.T) {
	for n, kept := range map[int]bool{1: false, proofLen - 1: false, proofLen: true, proofLen + 1: false} {
		k := &tokenv1alpha1.RingKey{Proof: make([]byte, n)}
		if bound(k); (k.GetProof() != nil) != kept {
			t.Errorf("a proof of %d octets: kept = %v", n, k.GetProof() != nil)
		}
	}
	for n, kept := range map[int]bool{maxBlob: true, maxBlob + 1: false} {
		k := &tokenv1alpha1.RingKey{Source: tokenv1alpha1.KeySource_KEY_SOURCE_WRAPPED_PAIR, State: stateActive, WrappedBlob: make([]byte, n)}
		if bound(k); (k.GetWrappedBlob() != nil) != kept {
			t.Errorf("a blob of %d octets: kept = %v", n, k.GetWrappedBlob() != nil)
		}
	}
}

// A full item forgets what is not believed before any tombstone, and the tombstones from the oldest.
func TestAFullItemForgetsWhatIsNotBelievedFirst(t *testing.T) {
	big := func(kid string, s tokenv1alpha1.KeyState, since int64) *tokenv1alpha1.RingKey {
		return &tokenv1alpha1.RingKey{Kid: kid, State: s, StateSinceUnixMs: since, KeyId: strings.Repeat("x", MaxRingItem/4)}
	}
	young, old, unproven, live := big("young", stateDropped, 9), big("old", stateDropped, 1), big("unproven", stateDropped, 0), big("live", stateActive, 5)
	for _, c := range []struct {
		keys []*tokenv1alpha1.RingKey
		want string
	}{
		{[]*tokenv1alpha1.RingKey{young, old, unproven, live}, "unproven"},
		{[]*tokenv1alpha1.RingKey{young, old, unproven, live, big("live-2", stateActive, 6)}, "unproven old"},
	} {
		var got []string
		for _, ch := range fit(&tokenv1alpha1.RingState{Keys: c.keys}, map[*tokenv1alpha1.RingKey]bool{unproven: true}) {
			got = append(got, ch.kid)
		}
		if strings.Join(got, " ") != c.want {
			t.Errorf("forgot %v, want %s", got, c.want)
		}
	}
}
