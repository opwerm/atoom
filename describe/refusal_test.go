package describe_test

import (
	"errors"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"atoom.id/describe"
)

// An error with no refusal in it is a driver that failed with nothing to say why, and nothing of it is passed on.
func TestRefusalOfAPlainError(t *testing.T) {
	err := describe.Refusal(errors.New("words of the picture"))
	if _, reason := describe.Classify(err); reason != describe.ReasonKilled || connect.CodeOf(err) != connect.CodeAborted ||
		strings.Contains(err.Error(), "words") {
		t.Errorf("%v", err)
	}
}
