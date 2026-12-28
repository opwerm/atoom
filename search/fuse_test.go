package search_test

import (
	"slices"
	"testing"

	"atoom.id/search"
)

func TestFuseJoinsByPlace(t *testing.T) {
	keys := func(ids ...string) (out []search.Key) {
		for _, id := range ids {
			out = append(out, search.Key{Scope: "s", ID: id})
		}
		return out
	}
	for _, c := range []struct {
		name  string
		k     int
		lists [][]search.Key
		want  []search.Key
	}{
		{"nothing", search.FuseK, nil, nil},
		{"one list keeps its order", search.FuseK, [][]search.Key{keys("a", "b", "c")}, keys("a", "b", "c")},
		{"in both lists beats first of one", search.FuseK, [][]search.Key{keys("a", "c"), keys("b", "c")}, keys("c", "a", "b")},
		{"equal: the better place, then the earlier list", search.FuseK, [][]search.Key{keys("a", "b"), keys("c", "d")}, keys("a", "c", "b", "d")},
		{"a name twice counts once", 0, [][]search.Key{keys("a", "b", "b", "b"), keys("c")}, keys("a", "c", "b")},
		{"a k below 0 is 0", -5, [][]search.Key{keys("a", "b")}, keys("a", "b")},
	} {
		if got := search.Fuse(c.k, c.lists...); !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	// The scope is a part of the name.
	two := search.Fuse(search.FuseK, []search.Key{{Scope: "a", ID: "x"}}, []search.Key{{Scope: "b", ID: "x"}})
	if len(two) != 2 {
		t.Errorf("one id of two scopes: %v", two)
	}
}
