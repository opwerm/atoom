package seal_test

import (
	"fmt"
	"os"
	"testing"

	"atoom.id/blocks/seal"
)

// testWraps is the mode of the blocks that the tests start. Every guarantee of the block holds in both, so the package's tests run once in
// each; the tests of what differs set their own.
var testWraps = seal.WrapsFirstForm

func TestMain(m *testing.M) {
	code := m.Run()
	if code == 0 {
		testWraps = seal.WrapsProven
		if code = m.Run(); code != 0 {
			fmt.Println("seal: the failure above is with Options.Wraps = WrapsProven")
		}
	}
	os.Exit(code)
}

// ecdhPerOpen is how many ECDH calls of the key port an open of a data key takes: with a proven wrap, one more for its maker.
func ecdhPerOpen() int64 {
	if testWraps == seal.WrapsProven {
		return 2
	}
	return 1
}

// The roots of the items of the mode under test: the wraps, counters and marks of proven wraps have names of their own.
func itemRoot(kind string) string {
	if testWraps == seal.WrapsProven {
		kind += "2"
	}
	return "seal/" + kind + "/"
}

func wrapRoot() string  { return itemRoot("wrap") }
func countRoot() string { return itemRoot("count") }
func markRoot() string  { return itemRoot("mark") }
