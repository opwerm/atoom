//go:build linux

package child

import "testing"

func TestSoftHyphensAreTakenOut(t *testing.T) {
	for in, want := range map[string]string{
		"":                         "",
		"so\u00adft hy\u00adphen":  "soft hyphen",
		"hy\u00ad\r\nphen next":    "hyphen next",
		"hy\u00ad \n  phen":        "hyphen",
		"hy\u00ad\u00ad\nphen":     "hyphen",
		"end\u00ad":                "end",
		"one\u00ad\n\ntwo":         "one\ntwo",
		"well-known, well-\nknown": "well-known, well-\nknown",
		"a \u00ad b":               "a  b",
	} {
		if got := unhyphen(in); got != want {
			t.Errorf("unhyphen(%q) = %q, want %q", in, got, want)
		}
	}
}
