package ssm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsssm "github.com/aws/aws-sdk-go-v2/service/ssm"
)

// Settings are the settings of the driver as a configuration file holds them, for a program that runs it from one (atoom-aws): the
// json tags are the keys.
type Settings struct {
	// Path and Parameters are the fields of Options of the same names.
	Path       string            `json:"path"`
	Parameters map[string]string `json:"parameters"`
}

// uncalled stands in for the client while settings are checked; it is never called.
type uncalled struct{ API }

// Check says what is wrong with the settings. It makes no client and calls nothing.
func (s Settings) Check() error {
	_, err := New(s.options(uncalled{}, nil))
	return err
}

func (s Settings) options(api API, log *slog.Logger) Options {
	return Options{SSM: api, Path: s.Path, Parameters: s.Parameters, Logger: log}
}

// Open makes the driver from settings and an AWS configuration: its region, credentials and endpoint are those of cfg. It calls
// nothing. log is the driver's Options.Logger.
func Open(cfg aws.Config, s Settings, log *slog.Logger) (*Service, error) {
	return New(s.options(awsssm.NewFromConfig(cfg), log))
}

// Probe reads one value and says whether it can be served, with its size and version and never the value. The error is a fixed word:
// the text of Parameter Store may name resources.
func (s *Service) Probe(ctx context.Context, name string) (string, error) {
	v, err := s.Value(ctx, name)
	if err != nil {
		switch {
		case errors.Is(err, ErrName):
			return "", errors.New("the name is not kebab-case")
		case errors.Is(err, ErrAbsent):
			return "", errors.New("no such parameter")
		case errors.Is(err, ErrBound):
			return "", errors.New("the value is over the limit")
		}
		return "", errors.New("Parameter Store failed")
	}
	return fmt.Sprintf("parameter ok: %d bytes, version %s", len(v.Data), v.Version), nil
}
