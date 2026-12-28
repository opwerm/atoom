package search

import (
	"cmp"
	"slices"
)

// FuseK is the usual k of Fuse: how little the first places are set apart from the next ones (Cormack, Clarke and Büttcher, 2009).
const FuseK = 60

// Key names a document in a list of hits.
type Key struct{ Scope, ID string }

// Fuse joins lists of hits, such as those of the words and those of the vectors, by the place of each document in each list
// (reciprocal rank fusion): a document scores the sum of 1/(k + place) over the lists that have it, its places counted from 1. Places
// are all that is used, since the scores of two lists do not compare. The largest score comes first; of equal scores the one with the
// better best place, and then the one that has that place in the earlier list. A document that a list names twice counts its first
// place. k below 0 is taken as 0.
//
// It reads no data and knows no grant: give it the hits of queries of one grant and the same filters. A rule that looks safe can still
// do worse than one list alone, so measure it on your own questions.
func Fuse(k int, lists ...[]Key) []Key {
	type at struct {
		score       float64
		place, list int // the best place, and the first list that has it
		in          int // the last list that counted, plus 1
	}
	all := map[Key]*at{}
	var out []Key
	for l, list := range lists {
		for i, key := range list {
			d := all[key]
			if d == nil {
				d = &at{place: i, list: l}
				all[key] = d
				out = append(out, key)
			}
			if d.in == l+1 {
				continue
			}
			d.in = l + 1
			d.score += 1 / float64(max(k, 0)+i+1)
			if i < d.place {
				d.place, d.list = i, l
			}
		}
	}
	slices.SortFunc(out, func(a, b Key) int {
		x, y := all[a], all[b]
		return cmp.Or(cmp.Compare(y.score, x.score), cmp.Compare(x.place, y.place), cmp.Compare(x.list, y.list))
	})
	return out
}
