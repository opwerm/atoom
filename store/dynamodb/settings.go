package dynamodb

import (
	"context"
	"log/slog"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsdynamodb "github.com/aws/aws-sdk-go-v2/service/dynamodb"
)

// Settings are the settings of the driver as a configuration file holds them, for a program that runs it from one (atoom-aws): the
// json tags are the keys. EntrySettings are those of the registry entry.
type Settings struct {
	// Table is Options.Table; empty is DefaultTable.
	Table string `json:"table"`
	// AllowRestore is Options.AllowRestore.
	AllowRestore bool `json:"allowRestore"`
	// CreateTable makes the table first if it is absent (EnsureTable), for a test or a first start.
	CreateTable bool `json:"createTable"`
}

// uncalled stands in for the client while settings are checked; it is never called.
type uncalled struct{ API }

// Check says what is wrong with the settings. It makes no client and calls nothing.
func (s Settings) Check() error {
	_, err := New(s.options(uncalled{}, nil))
	return err
}

func (s Settings) options(api API, log *slog.Logger) Options {
	return Options{DynamoDB: api, Table: s.Table, AllowRestore: s.AllowRestore, Logger: log}
}

// Open makes the driver from settings and an AWS configuration: its region, credentials and endpoint are those of cfg. It calls
// nothing, unless the settings say CreateTable. log is the driver's Options.Logger.
func Open(ctx context.Context, cfg aws.Config, s Settings, log *slog.Logger) (*Service, error) {
	client := awsdynamodb.NewFromConfig(cfg)
	svc, err := New(s.options(client, log))
	if err != nil {
		return nil, err
	}
	if s.CreateTable {
		if err := EnsureTable(ctx, client, s.Table); err != nil {
			return nil, err
		}
	}
	return svc, nil
}

// CreateTable makes the table of the settings if it is absent, and enables its time to live (EnsureTable).
func CreateTable(ctx context.Context, cfg aws.Config, s Settings) error {
	return EnsureTable(ctx, awsdynamodb.NewFromConfig(cfg), s.Table)
}

// Probe reads the table of the settings and says whether its keys are the ones the driver writes (CheckTable).
func Probe(ctx context.Context, cfg aws.Config, s Settings) error {
	return CheckTable(ctx, awsdynamodb.NewFromConfig(cfg), s.Table)
}
