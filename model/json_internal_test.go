package model

import (
	"strings"
	"testing"
)

func TestAnAnswerHoldsAtMostSoManyValues(t *testing.T) {
	list := func(n int) string { return "[" + strings.TrimSuffix(strings.Repeat("1,", n), ",") + "]" }
	if _, err := parseJSON(list(maxValues - 1)); err != nil {
		t.Error(err)
	}
	if _, err := parseJSON(list(maxValues)); err == nil {
		t.Error("one value more is taken")
	}
}
