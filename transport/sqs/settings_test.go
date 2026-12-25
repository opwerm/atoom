package sqs_test

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"

	"atoom.id/transport/sqs"
)

func TestSettings(t *testing.T) {
	const queue = "https://sqs.example/1/q.fifo"
	for _, s := range []sqs.Settings{{QueueURL: queue}, {QueueURL: queue, Emitter: "e", MessageGroup: "g", WaitTime: "0s", VisibilityTimeout: "30s"}} {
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
	if _, err := sqs.Open(aws.Config{Region: "eu-west-1"}, sqs.Settings{QueueURL: queue}, nil); err != nil {
		t.Fatal(err)
	}
}
