package appconfig

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/appconfigdata"
)

// Settings are the settings of the driver as a configuration file holds them, for a program that runs it from one (atoom-aws): the
// json tags are the keys.
type Settings struct {
	// Application, Environment and Profiles are the fields of Options of the same names.
	Application string            `json:"application"`
	Environment string            `json:"environment"`
	Profiles    map[string]string `json:"profiles"`
	// PollInterval is Options.PollInterval as a duration ("60s"); empty is AppConfig's own.
	PollInterval string `json:"pollInterval"`
}

// uncalled stands in for the client while settings are checked; it is never called.
type uncalled struct{ API }

// Check says what is wrong with the settings. It makes no client and calls nothing.
func (s Settings) Check() error {
	_, err := s.open(uncalled{}, nil)
	return err
}

func (s Settings) open(api API, log *slog.Logger) (*Service, error) {
	var poll time.Duration
	if s.PollInterval != "" {
		d, err := time.ParseDuration(s.PollInterval)
		if err != nil || d < 0 {
			return nil, errors.Join(ErrOptions, errors.New("appconfig: the setting pollInterval is a duration such as 60s, not negative; 0 is the default"))
		}
		poll = d
	}
	return New(Options{AppConfig: api, Application: s.Application, Environment: s.Environment, Profiles: s.Profiles, PollInterval: poll, Logger: log})
}

// Open makes the driver from settings and an AWS configuration: its region, credentials and endpoint are those of cfg. It calls
// nothing. log is the driver's Options.Logger.
func Open(cfg aws.Config, s Settings, log *slog.Logger) (*Service, error) {
	return s.open(appconfigdata.NewFromConfig(cfg), log)
}

// Probe reads one document and says whether it can be served, with its size and version and never its bytes. The error is a fixed
// word: AppConfig's own text may name resources.
func (s *Service) Probe(ctx context.Context, name string) (string, error) {
	doc, err := s.Document(ctx, name)
	if err != nil {
		switch {
		case errors.Is(err, ErrName):
			return "", errors.New("the name is not kebab-case")
		case errors.Is(err, ErrAbsent):
			return "", errors.New("no such configuration")
		case errors.Is(err, ErrBound):
			return "", errors.New("the configuration is over the limit")
		}
		return "", errors.New("AppConfig failed")
	}
	return fmt.Sprintf("configuration ok: %d bytes, version %s", len(doc.Data), doc.Version), nil
}
