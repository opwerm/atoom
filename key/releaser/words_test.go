package releaser

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strings"
	"testing"
)

// The refusal words of the PIN release are a closed list of the contract (atoom.key.pinrelease.v1alpha1, record 0080, section 6).
// This test holds it: a word that changes, or a new one used by the release calls, fails here. "no_pin" is the contract's too, for a
// driver that holds no PIN to give; a card driver says "locked". The other words of a release call (of the card and of the driver)
// are each driver's, and its own tests hold them.
func TestTheRefusalWordsOfThePINReleaseAreTheContracts(t *testing.T) {
	words := map[string]string{
		"reasonUnlocked":   "unlocked",
		"reasonLocked":     "locked",
		"reasonOneTimeKey": "one_time_key",
		"reasonSealed":     "sealed",
		"reasonPINRefused": "pin_refused",
		"reasonRequest":    "request_text",
		"reasonAnswer":     "answer_text",
		"reasonSignature":  "signature",
		"reasonUnlisted":   "peer",
		"reasonBoundary":   "boundary",
		"reasonPeerKeys":   "peer_keys",
		"reasonNotAllowed": "refused",
		"reasonStore":      "store",
	}
	have := map[string]string{
		"reasonUnlocked": reasonUnlocked, "reasonLocked": reasonLocked, "reasonOneTimeKey": reasonOneTimeKey,
		"reasonSealed": reasonSealed, "reasonPINRefused": reasonPINRefused, "reasonRequest": reasonRequest, "reasonAnswer": reasonAnswer,
		"reasonSignature": reasonSignature, "reasonUnlisted": reasonUnlisted, "reasonBoundary": reasonBoundary,
		"reasonPeerKeys": reasonPeerKeys, "reasonNotAllowed": reasonNotAllowed, "reasonStore": reasonStore,
	}
	for name, word := range words {
		if have[name] != word {
			t.Errorf("%s is %q, want %q", name, have[name], word)
		}
	}
	// Every reason that the release code names is on the list.
	var used []string
	file, err := parser.ParseFile(token.NewFileSet(), "releaser.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	ast.Inspect(file, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && strings.HasPrefix(id.Name, "reason") && id.Name != "reason" {
			used = append(used, id.Name)
		}
		return true
	})
	slices.Sort(used)
	for _, name := range slices.Compact(used) {
		if _, ok := words[name]; !ok {
			t.Errorf("the PIN release uses %s, which is not on the list of refusal words", name)
		}
	}
}
