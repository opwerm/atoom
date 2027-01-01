package codec

import (
	"testing"

	"google.golang.org/protobuf/types/descriptorpb"

	"atoom.id/common/internal/unknown"
)

// UninterpretedOption is a generated message with a bytes field, string_value.
const withAnUnknownName = `{"stringValue":"MTIzNDU2","zz":1}`

func TestTheFirstReadingLeavesNoOctets(t *testing.T) {
	m := &descriptorpb.UninterpretedOption{}
	if readWhole([]byte(withAnUnknownName), m) {
		t.Fatal("read whole")
	}
	if got := string(m.GetStringValue()); got != "\x00\x00\x00\x00\x00\x00" {
		t.Errorf("%q", got)
	}
}

func TestARequestWithAnUnknownNameIsStillReadRight(t *testing.T) {
	// With the refusal off the handler gets it, and with the refusal on the second reading does not hold the first one's zeros.
	for name, c := range map[string]interface{ Unmarshal([]byte, any) error }{
		"ignore": lenientJSONCodec{jsonCodec{nameJSON}},
		"refuse": strictJSONCodec{jsonCodec{nameJSON}},
	} {
		m := &descriptorpb.UninterpretedOption{}
		if err := c.Unmarshal([]byte(withAnUnknownName), m); err != nil || string(m.GetStringValue()) != "123456" {
			t.Errorf("%s: %v %q", name, err, m.GetStringValue())
		}
		if err := unknown.Check(m); (err == nil) != (name == "ignore") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
