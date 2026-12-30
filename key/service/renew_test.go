package service

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
)

func TestRefusalsOfOneMomentReadTheTokenFileOnce(t *testing.T) {
	file := filepath.Join(t.TempDir(), "token")
	write := func(token string) {
		if err := os.WriteFile(file, []byte(token+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	first := tokenDigest("first")
	l := &tokenLook{file: file}
	write("first")
	before := time.Now().Add(-time.Second)
	if l.renewed(first, before) {
		t.Error("the same token is another one")
	}
	write("second")
	if l.renewed(first, before) {
		t.Error("a refusal from before the last read reads the file again")
	}
	if !l.renewed(first, time.Now().Add(time.Second)) {
		t.Error("a refusal after the last read does not read the file")
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if l.renewed(first, time.Now().Add(time.Second)) {
		t.Error("no file is another token")
	}
}

func TestOneDataKeyIsOnePurposeScopeAndGeneration(t *testing.T) {
	of := func(purpose, scope string, generation byte, rest string) *openJob {
		envelope := append([]byte{1, 1, 0, 0, 0, generation}, rest...)
		return &openJob{item: &sealv1alpha1.OpenItem{Purpose: purpose, Scope: scope, Envelope: envelope}}
	}
	a, again := of("p", "s", 1, "one"), of("p", "s", 1, "two")
	purpose, scope, generation := of("q", "s", 1, "one"), of("p", "t", 1, "one"), of("p", "s", 2, "one")
	short := &openJob{item: &sealv1alpha1.OpenItem{Purpose: "p", Scope: "s", Envelope: []byte("x")}}
	got := byKey([]*openJob{a, purpose, scope, generation, again, short})
	want := [][]*openJob{{a, again}, {purpose}, {scope}, {generation}, {short}}
	if !slices.EqualFunc(got, want, slices.Equal[[]*openJob]) {
		t.Errorf("parts %v, want %v", got, want)
	}
}

// An open has one answer: what is turned away is not turned away again, and gets nothing of its call.
func TestAnOpenIsAnsweredOnce(t *testing.T) {
	b := &backend{}
	b.name(time.Now().Add(time.Minute))
	s := &Service{backends: []*backend{b}}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	j := job(ctx, 1)
	s.turnAway(b, []*openJob{j})
	if r := <-j.done; r.err == nil {
		t.Fatal("it was not turned away")
	}
	// The channel holds one: a second answer would stand in it.
	s.turnAway(b, []*openJob{j})
	if len(j.done) != 0 {
		t.Fatal("turned away twice")
	}
	key := []byte("key material")
	s.deliver(j, openResult{plaintext: key})
	if len(j.done) != 0 || !bytes.Equal(key, make([]byte, len(key))) {
		t.Errorf("the answer of its call came too: %q", key)
	}

	// And what has the answer of its call is not turned away.
	j = job(ctx, 1)
	s.deliver(j, openResult{plaintext: []byte("k")})
	<-j.done
	s.turnAway(b, []*openJob{j})
	if len(j.done) != 0 {
		t.Error("turned away after its answer")
	}
}
