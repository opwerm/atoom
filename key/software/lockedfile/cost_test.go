package lockedfile

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	"filippo.io/age"

	"atoom.id/key/purpose"
	"atoom.id/key/software"
)

// testLogN is the cost of the files of the tests where the cost is not what they test: scrypt at the real minimum takes seconds under the
// race detector. realFile and TestTheNormalMinimumHolds are at the real cost.
const testLogN = 10

// atReal is the file of realFile.
var atReal struct {
	once       sync.Once
	dir, keyID string
	err        error
}

func TestMain(m *testing.M) {
	// Before the tests lower it: what is shipped is the minimum of the record.
	if lowestLogN != 18 || minLogN != 18 {
		fmt.Fprintf(os.Stderr, "the package ships the lowest cost %d (constant %d), want 18\n", lowestLogN, minLogN)
		os.Exit(1)
	}
	lowestLogN = testLogN
	code := m.Run()
	if atReal.dir != "" {
		_ = os.RemoveAll(atReal.dir)
	}
	os.Exit(code)
}

// atTheRealMinimum runs f with the minimum of the package.
func atTheRealMinimum(f func()) {
	keep := lowestLogN
	defer func() { lowestLogN = keep }()
	lowestLogN = minLogN
	f()
}

// realFile is one ES384 file for all the tests that need the real cost, made by Create with its defaults.
func realFile(t *testing.T) (path, keyID string) {
	t.Helper()
	atReal.once.Do(func() {
		if atReal.dir, atReal.err = os.MkdirTemp("", "lockedfile"); atReal.err != nil {
			return
		}
		atTheRealMinimum(func() {
			var k software.Key
			k, atReal.err = Create(filepath.Join(atReal.dir, "key.age"), purpose.ES384, pass(), Options{})
			atReal.keyID = k.KeyID
		})
	})
	if atReal.err != nil {
		t.Fatal(atReal.err)
	}
	return filepath.Join(atReal.dir, "key.age"), atReal.keyID
}

// withCost is the file with another cost in its header.
func withCost(t *testing.T, raw []byte, from, to int) []byte {
	t.Helper()
	old := []byte(" " + strconv.Itoa(from) + "\n")
	if !bytes.Contains(raw, old) {
		t.Fatalf("no cost %d in the header", from)
	}
	return bytes.Replace(raw, old, []byte(" "+strconv.Itoa(to)+"\n"), 1)
}

// The numbers of the record, and at the real cost: Create writes 18, the age library opens that file as the plain command does, and
// without the seam nothing below 18 or above 19 is read, nor an option outside 18 to 22 taken, before scrypt runs.
func TestTheNormalMinimumHolds(t *testing.T) {
	if minLogN != 18 || defaultMaxLogN != 19 || maxLogN != 22 || usualMaxLog != defaultMaxLogN {
		t.Fatal("other costs than the record says")
	}
	path, keyID := realFile(t)
	raw := read(t, path)
	if n, err := cost(raw); err != nil || n != 18 {
		t.Fatalf("Create wrote cost %d, %v", n, err)
	}
	id, err := age.NewScryptIdentity(phrase)
	if err != nil {
		t.Fatal(err)
	}
	r, err := age.Decrypt(bytes.NewReader(raw), id)
	if err != nil {
		t.Fatal(err)
	}
	der, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if got, _, err := software.Identify(purpose.ES384, der); err != nil || got != keyID {
		t.Fatal("age reads another content", err)
	}
	atTheRealMinimum(func() {
		if n := allocated(func() {
			for _, c := range []struct {
				to int
				o  Options
			}{{17, Options{}}, {20, Options{}}, {23, Options{MaxLogN: 22}}} {
				opens(t, "cost "+strconv.Itoa(c.to), write(t, withCost(t, raw, 18, c.to)), purpose.ES384, keyID, phrase, c.o, ErrCost)
			}
		}); n > 16<<20 {
			t.Errorf("a refused cost allocated %d octets: scrypt ran", n)
		}
		for _, o := range []Options{{LogN: 17}, {LogN: 20}, {LogN: -1}, {MaxLogN: 17}, {MaxLogN: 23}, {LogN: 21, MaxLogN: 20}} {
			p := pass()
			if _, err := Create(filepath.Join(t.TempDir(), "k"), purpose.ES384, p, o); err != ErrCost { //nolint:errorlint // the value itself
				t.Errorf("Create %+v: %v", o, err)
			}
			wiped(t, p)
			opens(t, "Open with options out of bounds", path, purpose.ES384, keyID, phrase, o, ErrCost)
		}
	})
}

// A file above the usual highest cost is read only by a host that raises MaxLogN.
func TestMaxLogNRaisesTheHighestCost(t *testing.T) {
	keep := usualMaxLog
	defer func() { usualMaxLog = keep }()
	usualMaxLog = testLogN + 1
	path := filepath.Join(t.TempDir(), "k")
	k, err := Create(path, purpose.ES384, pass(), Options{LogN: testLogN + 2, MaxLogN: testLogN + 2})
	if err != nil {
		t.Fatal(err)
	}
	opens(t, "above the usual highest cost", path, purpose.ES384, k.KeyID, phrase, Options{}, ErrCost)
	opens(t, "with MaxLogN raised", path, purpose.ES384, k.KeyID, phrase, Options{MaxLogN: testLogN + 2}, nil)
}
