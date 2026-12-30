package service

import (
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRefusalsOfOneMomentReadTheTokenFileOnce(t *testing.T) {
	file := filepath.Join(t.TempDir(), "token")
	write := func(token string) {
		if err := os.WriteFile(file, []byte(token+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	first := sha256.Sum256([]byte("Bearer first"))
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
