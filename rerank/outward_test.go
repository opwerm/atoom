package rerank

import (
	"errors"
	"testing"

	"connectrpc.com/connect"

	"atoom.id/common/refusal"
)

func TestWhatTheGateSaysGoesOutAsTheContractSaysIt(t *testing.T) {
	// A field of the task the gate was given is not a field of the request.
	for field, out := range map[string]string{"inputs": "", "version": "", "allowed_reach": "allowed_reach", "allowed_regions": "allowed_regions"} {
		err := outward(refusal.New(connect.CodeFailedPrecondition, ReasonReach, field))
		var cerr *connect.Error
		if !errors.As(err, &cerr) {
			t.Fatal(err)
		}
		if got, _ := refusal.FieldPath(cerr); got != out {
			t.Errorf("field %q goes out as %q", field, got)
		}
	}
	err := outward(errors.New("a message of the server"))
	if _, reason := Classify(err); reason != ReasonKilled || connect.CodeOf(err) != connect.CodeAborted {
		t.Errorf("an error with no code: %v", err)
	}
}
