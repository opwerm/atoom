package main

import (
	"bytes"
	"context"
	"testing"
)

func TestUsage(t *testing.T) {
	for _, args := range [][]string{nil, {"version"}, {"serve"}, {"serve", "--socket", "/s", "more"}, {"serve", "--socket", "/s", "--changelog-retention", "169h"}, {"serve", "--unknown"}} {
		var stderr bytes.Buffer
		if code := run(context.Background(), args, &stderr); code != 2 || stderr.Len() == 0 {
			t.Errorf("%q: %d, %q", args, code, stderr.String())
		}
	}
}

func TestServe(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var stderr bytes.Buffer
	if code := run(ctx, []string{"serve", "--socket", t.TempDir() + "/s"}, &stderr); code != 0 {
		t.Errorf("a serve that is told to stop: %d, %q", code, stderr.String())
	}
}
