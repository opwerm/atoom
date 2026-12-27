package unseal

import (
	"bufio"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// The recovery paper, version 1 (README.md, "The paper"): the ML-KEM half of a pair, written by hand on eight lines with check digits.
const (
	paperLines = 8
	alphabet   = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	paperEnd   = " recovery paper, version 1"
)

// readPaper reads a paper from a file, or from somebody who types it: ask then gets the question before each line, and a line that is wrong is asked for again.
// A nil ask means a file, and the first wrong line ends the reading. No error holds what was written.
func readPaper(in io.Reader, ask func(string)) ([]byte, error) {
	lines := bufio.NewScanner(in)
	next := func(question string) (string, error) {
		if ask != nil {
			ask(question)
		}
		for lines.Scan() {
			if t := strings.TrimSpace(lines.Text()); t != "" {
				return t, nil
			}
		}
		if err := lines.Err(); err != nil {
			return "", fmt.Errorf("%w: the paper: %w", ErrKeys, err)
		}
		return "", fmt.Errorf("%w: the paper ends too early", ErrKeys)
	}
	// each asks until parse takes a line, or fails at once for a file.
	each := func(question string, parse func(string) error) error {
		for {
			t, err := next(question)
			if err != nil {
				return err
			}
			if err = parse(t); err == nil {
				return nil
			}
			if ask == nil {
				return fmt.Errorf("%w: the paper: %w", ErrKeys, err)
			}
			ask(err.Error() + ". Once more.\n")
		}
	}

	var check, public string
	seed := make([]byte, 0, seedSize)
	err := each("The first line of the paper: ", func(t string) error {
		name, ok := strings.CutSuffix(strings.ToLower(t), paperEnd)
		if !ok || name == "" {
			return errors.New("the first line does not end with \"" + strings.TrimSpace(paperEnd) + "\"")
		}
		check = name + " recovery paper v1"
		return nil
	})
	if err == nil {
		err = each("The line \"key\": ", func(t string) error {
			if _, ok := strings.CutPrefix(strings.ToLower(t), "key:"); !ok {
				return errors.New("this line begins with \"key:\"")
			}
			return nil
		})
	}
	if err == nil {
		err = each("The line \"public half\": ", func(t string) error {
			v, ok := strings.CutPrefix(strings.ToLower(t), "public half:")
			public = strings.TrimSpace(v)
			if b, err := hex.DecodeString(public); !ok || err != nil || len(b) != 4 {
				return errors.New("this line is \"public half:\" and 8 characters")
			}
			return nil
		})
	}
	for n := 1; n <= paperLines && err == nil; n++ {
		err = each(fmt.Sprintf("Line %d: ", n), func(t string) error {
			octets, err := paperLine(check, n, t)
			seed = append(seed, octets...)
			return err
		})
	}
	if err != nil {
		clear(seed)
		return nil, err
	}
	key, err := seedPublic(seed)
	if err != nil {
		return nil, err
	}
	if sum := sha256.Sum256(key); hex.EncodeToString(sum[:4]) != public {
		clear(seed)
		return nil, fmt.Errorf("%w: the lines of the paper are not those of its public half", ErrKeys)
	}
	return seed, nil
}

// paperLine reads one line: its number, if it is there, and 16 characters, of which the last three are check digits over the name of the form, the number of the
// line and its octets.
func paperLine(check string, n int, text string) ([]byte, error) {
	bad := func(why string) ([]byte, error) { return nil, fmt.Errorf("line %d: %s", n, why) }
	if first, rest, ok := strings.Cut(text, " "); ok && len(first) == 1 {
		if first != strconv.Itoa(n) {
			return bad("another number is in front of it")
		}
		text = rest
	}
	text = strings.NewReplacer(" ", "", "\t", "", "-", "", "O", "0", "I", "1", "L", "1").Replace(strings.ToUpper(text))
	if len(text) != 16 {
		return bad(fmt.Sprintf("%d characters, not 16", len(text)))
	}
	var bits [2]uint64 // the 65 bits of the octets with a zero in front, and the check digits
	for i, c := range []byte(text) {
		v := strings.IndexByte(alphabet, c)
		switch {
		case v < 0:
			return bad("a character that is not used")
		case i == 0 && v > 15:
			return bad("the first character is 0 to 9 or A to F")
		case i < 13:
			bits[0] = bits[0]<<5 | uint64(v)
		default:
			bits[1] = bits[1]<<5 | uint64(v)
		}
	}
	octets := binary.BigEndian.AppendUint64(nil, bits[0])
	sum := sha256.Sum256(append(append([]byte(check), byte(n)), octets...)) //nolint:gosec // a line has a number from 1 to 8
	if uint64(sum[0])<<7|uint64(sum[1])>>1 != bits[1] {
		return bad("the check digits do not fit: look at it again")
	}
	return octets, nil
}
