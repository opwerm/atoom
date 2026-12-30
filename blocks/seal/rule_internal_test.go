package seal

import (
	"errors"
	"math"
	"testing"
)

// The walk of the rule and the choice of a free number, at the ends of the numbers: neither sum wraps around.
func TestRuleArithmetic(t *testing.T) {
	const end = uint32(math.MaxUint32)
	for name, c := range map[string]struct {
		set        []uint32
		base, want uint32
	}{
		"nothing":                   {nil, 1, 0},
		"a step":                    {[]uint32{1025}, 1, 1025},
		"more than a step":          {[]uint32{1026}, 1, 0},
		"a base near the end":       {[]uint32{1, end}, end - 1, end},
		"a base at the end":         {[]uint32{2, end}, end, end},
		"the end is far from small": {[]uint32{1, end}, 1, 1},
	} {
		if got := take(c.set, c.base); got != c.want {
			t.Errorf("take %s: %d, want %d", name, got, c.want)
		}
	}
	for name, c := range map[string]struct {
		after, top uint32
		used       []uint32
		want       uint32
		err        error
	}{
		"the next":                   {after: 1, top: 1, want: 2},
		"past used ones":             {after: 1, top: 1, used: []uint32{2, 3}, want: 4},
		"the last within reach":      {after: 1024, top: 1, want: 1025},
		"none within reach":          {after: 1025, top: 1, err: errFull},
		"the last number":            {after: end - 1, top: end - 1, want: end},
		"above the last number":      {after: end, top: end, err: errExhausted},
		"the last number is used":    {after: end - 1, top: end - 1, used: []uint32{end}, err: errExhausted},
		"the end is within reach":    {after: end - 2, top: end - 2, used: []uint32{end - 1, end}, err: errExhausted},
		"the end is just past reach": {after: end - 1025, top: end - 1025, used: nil, want: end - 1024},
	} {
		used := map[uint32]bool{}
		for _, g := range c.used {
			used[g] = true
		}
		if got, err := free(c.after, c.top, used); got != c.want || !errors.Is(err, c.err) {
			t.Errorf("free %s: %d, %v; want %d, %v", name, got, err, c.want, c.err)
		}
	}
}
