package ctaphid

import "testing"

func TestListsSelection(t *testing.T) {
	text := func(s string) []byte { return append([]byte{0x60 + byte(len(s))}, s...) } //nolint:gosec // short texts
	join := func(parts ...[]byte) (out []byte) {
		for _, p := range parts {
			out = append(out, p...)
		}
		return out
	}
	for name, c := range map[string]struct {
		b    []byte
		want bool
	}{
		"only":              {join([]byte{0xA1, 0x01, 0x81}, text("FIDO_2_1")), true},
		"among others":      {join([]byte{0xB8, 0x18, 0x01, 0x83}, text("U2F_V2"), text("FIDO_2_0"), text("FIDO_2_1")), true},
		"later only":        {join([]byte{0xA1, 0x01, 0x81}, text("FIDO_2_3")), true},
		"later among old":   {join([]byte{0xA1, 0x01, 0x82}, text("FIDO_2_0"), text("FIDO_2_3")), true},
		"a count in a byte": {join([]byte{0xA1, 0x01, 0x98, 0x01}, text("FIDO_2_1")), true},
		"preview only":      {join([]byte{0xA1, 0x01, 0x81, 0x6C}, []byte("FIDO_2_1_PRE")), false},
		"another version":   {join([]byte{0xA1, 0x01, 0x81}, text("FIDO_2_2")), false},
		"older":             {join([]byte{0xA1, 0x01, 0x81}, text("FIDO_2_0")), false},
		"empty":             {nil, false},
		"empty map":         {[]byte{0xA0}, false},
		"another field":     {join([]byte{0xA1, 0x02, 0x81}, text("FIDO_2_1")), false},
		"not a list":        {join([]byte{0xA1, 0x01}, text("FIDO_2_1")), false},
		"cut":               {[]byte{0xA1, 0x01, 0x81, 0x68, 'F'}, false},
		"broken after it":   {join([]byte{0xA1, 0x01, 0x82}, text("FIDO_2_1")), false},
	} {
		if got := listsSelection(c.b); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func FuzzListsSelection(f *testing.F) {
	f.Add(append([]byte{0xA1, 0x01, 0x81, 0x68}, "FIDO_2_1"...))
	f.Add([]byte{0xB9, 0xFF, 0xFF, 0x01, 0x99, 0xFF, 0xFF, 0x78})
	f.Fuzz(func(_ *testing.T, b []byte) { listsSelection(b) })
}
