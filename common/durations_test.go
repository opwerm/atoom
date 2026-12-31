package common_test

import (
	"encoding/json"
	"os"
	"testing"
	"time"
)

// The cases that the Rust twin reads too (common/src/duration.rs): a setting of Go is read by time.ParseDuration and refuses a
// negative one.
func TestDurationsAreWrittenOneWay(t *testing.T) {
	raw, err := os.ReadFile("testdata/durations.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Cases []struct {
			Text string
			Ns   *int64
		}
	}
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc.Cases) == 0 {
		t.Fatalf("the cases: %v", err)
	}
	for _, c := range doc.Cases {
		d, err := time.ParseDuration(c.Text)
		taken := err == nil && d >= 0
		if taken != (c.Ns != nil) || taken && int64(d) != *c.Ns {
			t.Errorf("%q: %v, %v", c.Text, d, err)
		}
	}
}
