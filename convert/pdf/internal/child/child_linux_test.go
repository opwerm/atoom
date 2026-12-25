//go:build linux

package child

import (
	"testing"
	"unicode/utf16"
)

func TestJoin(t *testing.T) {
	const lost = "\ufffd"
	face := utf16.Encode([]rune("\U0001F600"))
	high, low := rune(face[0]), rune(face[1])
	for name, tc := range map[string]struct {
		units []rune
		room  uint64
		want  string
		more  bool
	}{
		"a pair":                {[]rune{'a', high, low, 'b'}, 100, "a\U0001F600b", false},
		"a high half alone":     {[]rune{high, 'b'}, 100, lost + "b", false},
		"a high half at an end": {[]rune{'a', high}, 100, "a" + lost, false},
		"a low half alone":      {[]rune{low, 'b'}, 100, lost + "b", false},
		"two high halves":       {[]rune{high, high, low}, 100, lost + "\U0001F600", false},
		"no code":               {[]rune{'a', 0, 'b'}, 100, "ab", false},
		"a whole character":     {[]rune{0x1F600}, 100, "\U0001F600", false},
		"room for the pair":     {[]rune{'a', high, low}, 5, "a\U0001F600", false},
		"no room for the pair":  {[]rune{'a', high, low}, 4, "a", true},
	} {
		t.Run(name, func(t *testing.T) {
			got, more, err := join(len(tc.units), tc.room, func(i int) (rune, error) { return tc.units[i], nil })
			if err != nil || got != tc.want || more != tc.more {
				t.Errorf("%q, more %v, %v; want %q, more %v", got, more, err, tc.want, tc.more)
			}
		})
	}
}
