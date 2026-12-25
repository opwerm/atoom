package cleantext_test

import (
	"testing"

	"atoom.id/common/cleantext"
)

func TestClean(t *testing.T) {
	for in, want := range map[string]string{
		"a\x00b\x07\x1b\x7f\u0085c\r\n\td":                                       "abc\n\td",
		"\u202aa\u202eb\u2066c\u2069":                                            "abc",
		"\ufeffa\u2060b\u2061\u2062\u2063\u2064c":                                "abc",
		"a\U000e0000\U000e0041\U000e007fb\U000e0100\U000e01efc":                  "abc",
		"a\u2028b\u2029c":                                                        "a\nb\nc",
		"a\u206a\u206fb\u3164\u115f\u1160\uffa0c\U0001d173\U0001d17a":            "abc",
		"a\u00ad\u2065\ufe00\ufe0f\u115e\u1161\u3163\uffa1\U0001d172\U0001d17bb": "a\u00ad\u2065\ufe00\ufe0f\u115e\u1161\u3163\uffa1\U0001d172\U0001d17bb",
		"a\xffb": "ab",
		"a\u200b\u200c\u200d\u200e\u200f\u061c\u2065\ufe0f\U000e01f0b": "a\u200b\u200c\u200d\u200e\u200f\u061c\u2065\ufe0f\U000e01f0b",
	} {
		got := cleantext.Clean(in)
		if got != want {
			t.Errorf("%+q: %+q, want %+q", in, got, want)
		}
		for _, r := range got {
			if cleantext.Forbidden(r) {
				t.Errorf("%+q: %U is left", in, r)
			}
		}
	}
}
