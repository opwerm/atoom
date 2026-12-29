//go:build linux

package confine_test

import (
	"testing"

	"atoom.id/convert/confine"
)

// A child gets nothing of the environment of the driver: no address for telemetry reaches it, so none can be taken from there.
func TestAChildHasAnEmptyEnvironment(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:4318")
	t.Setenv("OTEL_TRACES_EXPORTER", "otlp")
	out, err := confine.Command(t.Context(), []string{"/usr/bin/env"}, false).Output()
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 0 {
		t.Errorf("the child has an environment: %q", out)
	}
}
