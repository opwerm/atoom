package sealedfile

import (
	"bytes"
	"crypto/ecdh"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"testing"

	"filippo.io/age"

	"atoom.id/key/pair"
)

// The test vectors of the form (record 0079, section 2). THEY ARE NEVER EDITED: a change that fails them is a change of the form, which gets a new
// name and a new directory beside this one.
func TestTheVectors(t *testing.T) {
	read := func(name string) []byte {
		t.Helper()
		b, err := os.ReadFile(filepath.Join("testdata", "v1", filepath.Base(name)))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	var v struct {
		Form  string `json:"form"`
		Age   string `json:"age"`
		Later string `json:"age_later"`
		Seed  string `json:"pair_mlkem1024_seed"`
		P384  string `json:"pair_p384_private"`
		Newer string `json:"newer_headers"`
		Opens []struct {
			File, ID, SHA256 string
			Fields           map[string]string
			Size             int64
			SealedSize       int64  `json:"sealed_size"`
			SealedSHA256     string `json:"sealed_sha256"`
		} `json:"opens"`
		Refused []struct{ File, ID, Why string } `json:"refused"`
	}
	if err := json.Unmarshal(read("vectors.json"), &v); err != nil {
		t.Fatal(err)
	}
	if v.Form != Form || len(v.Opens) != 2 || len(v.Refused) != 3 {
		t.Fatalf("%q, %d that open, %d refused", v.Form, len(v.Opens), len(v.Refused))
	}
	recovery, err := age.ParseHybridIdentity(v.Age)
	if err != nil {
		t.Fatal(err)
	}
	later, err := age.ParseHybridIdentity(v.Later)
	if err != nil {
		t.Fatal(err)
	}
	seed, err1 := hex.DecodeString(v.Seed)
	scalar, err2 := hex.DecodeString(v.P384)
	if err := errors.Join(err1, err2); err != nil {
		t.Fatal(err)
	}
	half, err := ecdh.P384().NewPrivateKey(scalar)
	if err != nil {
		t.Fatal(err)
	}
	p, err := pair.NewPrivate(seed, half.PublicKey(), pair.Software(half))
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string]Identity{"age": WithAge(recovery), "pair": WithPair(p)}

	// whole reads a file by offset and as a stream.
	whole := func(file []byte, id string, i Identity, newer ...[]byte) (*File, error) {
		f, err := Open(ctx, bytes.NewReader(file), int64(len(file)), id, []Identity{i}, newer...)
		if err == nil {
			err = f.Verify()
		}
		s, err2 := OpenStream(ctx, bytes.NewReader(file), id, []Identity{i}, newer...)
		if err2 == nil {
			_, err2 = io.Copy(io.Discard, s)
		}
		if (err == nil) != (err2 == nil) {
			t.Errorf("by offset %v, as a stream %v", err, err2)
		}
		return f, err
	}
	for _, c := range v.Opens {
		file := read(c.File)
		if int64(len(file)) != c.SealedSize || c.SealedSHA256 != sumOf(file) {
			t.Fatalf("%s was edited", c.File)
		}
		for name, i := range keys {
			f, err := whole(file, c.ID, i)
			if err != nil || f.Size != c.Size || f.SHA256 != c.SHA256 || !maps.Equal(f.Fields, c.Fields) {
				t.Errorf("%s with %s: %+v, %v", c.File, name, f, err)
			}
		}
	}
	for _, c := range v.Refused {
		for name, i := range keys {
			if _, err := whole(read(c.File), c.ID, i); err == nil {
				t.Errorf("%s with %s was taken: %s", c.File, name, c.Why)
			}
		}
	}

	// The list has two entries for the first file: one that fits, and one of another sealing under the same id. The newer key opens the file with both in any order.
	var newer [][]byte
	if err := ReadList(bytes.NewReader(read(v.Newer)), func(id string, header []byte) error {
		if id != v.Opens[0].ID {
			return fmt.Errorf("an entry of %q", id)
		}
		newer = append(newer, header)
		return nil
	}); err != nil || len(newer) != 2 {
		t.Fatalf("%d entries, %v", len(newer), err)
	}
	file := read(v.Opens[0].File)
	for _, headers := range [][][]byte{newer, {newer[1], newer[0]}} {
		if _, err := whole(file, v.Opens[0].ID, WithAge(later), headers...); err != nil {
			t.Error(err)
		}
	}
	for name, headers := range map[string][][]byte{"none": nil, "the other sealing": {newer[1]}} {
		if _, err := whole(file, v.Opens[0].ID, WithAge(later), headers...); !errors.Is(err, ErrKey) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
