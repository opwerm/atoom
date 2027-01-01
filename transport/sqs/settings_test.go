package sqs_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"

	"atoom.id/transport/sqs"
)

func TestSettings(t *testing.T) {
	const queue = "https://sqs.example/1/q.fifo"
	// The emitter has no default: without one, or with an empty one (the same value here), nothing is made. "local" is a name like
	// another when it is written out.
	for name, s := range map[string]sqs.Settings{"none": {QueueURL: queue}, "empty": {QueueURL: queue, Emitter: ""}} {
		err := s.Check()
		_, openErr := sqs.Open(aws.Config{Region: "eu-west-1"}, s, nil)
		for _, err := range []error{err, openErr} {
			if !errors.Is(err, sqs.ErrOptions) || !strings.Contains(err.Error(), "emitter") {
				t.Errorf("%s: %v", name, err)
			}
		}
	}
	// A name that every Emit would refuse makes nothing, and the error names the setting and not the value.
	for _, name := range []string{"s3cret\x00name", "s3cret\uffff", "s3cret\xffname"} {
		s := sqs.Settings{QueueURL: queue, Emitter: name}
		err := s.Check()
		_, openErr := sqs.Open(aws.Config{Region: "eu-west-1"}, s, nil)
		for _, err := range []error{err, openErr} {
			if !errors.Is(err, sqs.ErrOptions) || !strings.Contains(err.Error(), "setting emitter") || strings.Contains(err.Error(), "s3cret") {
				t.Errorf("%q: %v", name, err)
			}
		}
	}
	for _, s := range []sqs.Settings{{QueueURL: queue, Emitter: "local"}, {QueueURL: queue, Emitter: "e", MessageGroup: "g", WaitTime: "0s", VisibilityTimeout: "30s"}} {
		if err := s.Check(); err != nil {
			t.Fatal(err)
		}
	}
	for name, s := range map[string]sqs.Settings{
		"no queue":                  {},
		"a standard queue":          {QueueURL: "https://sqs.example/1/q"},
		"a bad wait time":           {QueueURL: queue, WaitTime: "long"},
		"a long wait time":          {QueueURL: queue, WaitTime: "1m"},
		"a bad visibility timeout":  {QueueURL: queue, VisibilityTimeout: "x"},
		"a part of a second waited": {QueueURL: queue, WaitTime: "1500ms"},
	} {
		if err := s.Check(); err == nil {
			t.Errorf("%s: passed", name)
		}
	}
	if _, err := sqs.Open(aws.Config{Region: "eu-west-1"}, sqs.Settings{QueueURL: queue, Emitter: "local"}, nil); err != nil {
		t.Fatal(err)
	}
}
