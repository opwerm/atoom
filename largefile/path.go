package largefile

import (
	"strings"
	"unicode/utf8"
)

// The limits of a path, those of the blob port.
const (
	PathMax    = 1024 // bytes
	SegmentMax = 255  // bytes of one segment
	DepthMax   = 32   // segments
)

// ValidPath says whether p is a path of the port: segments joined by "/", none empty, none starting with a dot (so there is no "."
// and no ".."), none with a NUL or over [SegmentMax] bytes, at most [DepthMax] of them and [PathMax] bytes in all.
func ValidPath(p string) bool { return validPath(p, false) }

// ValidPrefix is [ValidPath] for the prefix of a listing, whose last segment may be partial or empty.
func ValidPrefix(p string) bool { return validPath(p, true) }

func validPath(p string, prefix bool) bool {
	if len(p) > PathMax || !utf8.ValidString(p) || strings.Count(p, "/") >= DepthMax {
		return false
	}
	parts := strings.Split(p, "/")
	for i, s := range parts {
		partial := prefix && i == len(parts)-1
		if (s == "" && !partial) || strings.HasPrefix(s, ".") || len(s) > SegmentMax || strings.ContainsRune(s, 0) {
			return false
		}
	}
	return true
}
