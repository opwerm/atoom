package ctaphid

// versionSelection is the version text of the keys that have authenticatorSelection.
const versionSelection = "FIDO_2_1"

// The CBOR major types that are read here.
const (
	cborText  = 3
	cborArray = 4
	cborMap   = 5
)

// listsFIDO21 reports whether the answer to getInfo lists FIDO_2_1. The answer is a map in the canonical order of CTAP2, so its
// first field is the list of versions (field 1). Anything that is not so is false: no selection goes to such a key.
func listsFIDO21(b []byte) bool {
	n, b, ok := cborHead(b, cborMap)
	if !ok || n == 0 || len(b) == 0 || b[0] != 0x01 {
		return false
	}
	n, b, ok = cborHead(b[1:], cborArray)
	if !ok {
		return false
	}
	found := false
	for range n {
		size, rest, ok := cborHead(b, cborText)
		if !ok || size > len(rest) {
			return false
		}
		found = found || string(rest[:size]) == versionSelection
		b = rest[size:]
	}
	return found
}

// cborHead reads the head of an item of the wanted major type, with a count of at most two bytes.
func cborHead(b []byte, major byte) (n int, rest []byte, ok bool) {
	if len(b) == 0 || b[0]>>5 != major {
		return 0, nil, false
	}
	switch info := b[0] & 0x1F; {
	case info < 24:
		return int(info), b[1:], true
	case info == 24 && len(b) >= 2:
		return int(b[1]), b[2:], true
	case info == 25 && len(b) >= 3:
		return int(b[1])<<8 | int(b[2]), b[3:], true
	}
	return 0, nil, false
}
