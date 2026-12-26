package scanopenai

import (
	"testing"

	"connectrpc.com/connect"

	"atoom.id/common/refusal"
	"atoom.id/convert"
	"atoom.id/model"
)

// The model's gate has as many places as the gate of the files, so no call through the port finds it full: the answer for it is
// held here. A job cannot say busy, and it is nothing of the file's.
func TestABusyModelIsEngine(t *testing.T) {
	_, err := new(Driver).refused(refusal.New(connect.CodeResourceExhausted, model.ReasonBusy, ""))
	if _, reason := convert.Classify(err); reason != convert.ReasonEngine {
		t.Errorf("%v", err)
	}
}
