//go:build linux

package child

import "strings"

const softHyphen = "\u00ad"

// unhyphen takes the soft hyphens out of a text, so that a search finds the word. One at the end of a line joins the two halves of
// its word. The ordinary hyphen stays.
func unhyphen(s string) string {
	if !strings.Contains(s, softHyphen) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for {
		before, after, found := strings.Cut(s, softHyphen)
		b.WriteString(before)
		if !found {
			return b.String()
		}
		s = after
		if next, ok := strings.CutPrefix(strings.TrimLeft(s, " \t\r"), "\n"); ok {
			s = strings.TrimLeft(next, " \t")
		}
	}
}
