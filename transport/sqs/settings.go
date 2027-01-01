package sqs

import (
	"errors"
	"log/slog"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awssqs "github.com/aws/aws-sdk-go-v2/service/sqs"
)

// Settings are the settings of the driver as a configuration file holds them, for a program that runs it from one (atoom-aws): the
// json tags are the keys.
type Settings struct {
	// QueueURL is Options.QueueURL.
	QueueURL string `json:"queueUrl"`
	// Emitter is the name every message emitted through the server carries. Required: it has no default.
	Emitter string `json:"emitter"`
	// MessageGroup is Options.MessageGroupID.
	MessageGroup string `json:"messageGroup"`
	// WaitTime is the long poll of each receive as a duration, whole seconds up to 20s; empty is DefaultWaitTime, "0s" polls short.
	WaitTime string `json:"waitTime"`
	// VisibilityTimeout is Options.VisibilityTimeout as a duration; empty is the queue's.
	VisibilityTimeout string `json:"visibilityTimeout"`
}

// uncalled stands in for the client while settings are checked; it is never called.
type uncalled struct{ API }

// Check says what is wrong with the settings. It makes no client and calls nothing.
func (s Settings) Check() error {
	_, err := s.open(uncalled{}, nil)
	return err
}

func (s Settings) open(api API, log *slog.Logger) (*Service, error) {
	wait, visibility := DefaultWaitTime, time.Duration(0)
	short := false
	if s.WaitTime != "" {
		d, err := time.ParseDuration(s.WaitTime)
		if err != nil {
			return nil, errors.Join(ErrOptions, errors.New("sqs: the setting waitTime is a duration such as 20s"))
		}
		wait, short = d, d == 0
	}
	if s.VisibilityTimeout != "" {
		d, err := time.ParseDuration(s.VisibilityTimeout)
		if err != nil {
			return nil, errors.Join(ErrOptions, errors.New("sqs: the setting visibilityTimeout is a duration such as 30s"))
		}
		visibility = d
	}
	if s.Emitter == "" {
		return nil, errors.Join(ErrOptions, errors.New("sqs: the setting emitter is required: the name that every message carries, as the consumer knows this sender"))
	}
	// New refuses such a name too, by the name of its option.
	if !carried(s.Emitter) {
		return nil, errors.Join(ErrOptions, errors.New("sqs: the setting emitter cannot be carried unchanged: "+uncarried))
	}
	return New(Options{SQS: api, QueueURL: s.QueueURL, Emitter: s.Emitter, MessageGroupID: s.MessageGroup, WaitTime: wait, ShortPoll: short,
		VisibilityTimeout: visibility, Logger: log})
}

// Open makes the driver from settings and an AWS configuration: its region, credentials and endpoint are those of cfg. It calls
// nothing. log is the driver's Options.Logger.
func Open(cfg aws.Config, s Settings, log *slog.Logger) (*Service, error) {
	return s.open(awssqs.NewFromConfig(cfg), log)
}
