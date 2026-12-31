package openai

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

// A declared type is the caller's text: one the driver does not take never reaches the log.
func TestTheLogNeverHoldsADeclaredTypeThatIsNotTaken(t *testing.T) {
	var logs bytes.Buffer
	d := &Driver{log: slog.New(slog.NewTextHandler(&logs, nil))}
	d.logKind(t.Context(), "a line", "audio/x-secret", "none")
	if got := logs.String(); !strings.Contains(got, "declared=other seen=none") || strings.Contains(got, "secret") {
		t.Error(got)
	}
}
