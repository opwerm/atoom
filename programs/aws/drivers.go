package atoomaws

import (
	"context"
	"log/slog"
	"maps"
	"net/http"
	"slices"

	"connectrpc.com/connect"
	"github.com/aws/aws-sdk-go-v2/aws"

	"atoom.id/blob/s3"
	"atoom.id/key/awskms"
	largefiles3 "atoom.id/largefile/s3"
	"atoom.id/source/appconfig"
	"atoom.id/source/ssm"
	"atoom.id/store/dynamodb"
	"atoom.id/transport/sqs"
)

// The drivers of the program: one library and one entry each (README.md, "Add a driver").

// service is what a driver serves.
type service interface {
	Handler(...connect.HandlerOption) (string, http.Handler)
}

// deleter is a driver that serves a delete service beside its own, when its settings say so.
type deleter interface {
	DeleteHandler(...connect.HandlerOption) (string, http.Handler)
}

// driverSpec is the entry of a driver.
type driverSpec struct {
	// key says that the driver serves keys: it does not run beside other drivers unless the file says so.
	key bool
	// aws is the service that the driver calls.
	aws awsService
	// load reads the settings (decode fills the driver's own settings type) and judges them. It makes no AWS client and calls nothing.
	load func(decode func(settings any) error) (loaded, error)
}

// loaded is a driver with judged settings.
type loaded struct {
	// material says that key material passes through this process in the clear: the process is hardened before any client is made.
	material bool
	// deletes says that the settings ask for the driver's delete service ([deleter]).
	deletes bool
	// readMax is the read limit of the server; 0 is the default of package socket.
	readMax int64
	// open makes the driver.
	open func(ctx context.Context, cfg aws.Config, log *slog.Logger) (service, error)
	// probe, when not nil, asks AWS whether the driver can serve, and reports; name is the document to read, for a driver that reads
	// documents (needsName).
	probe     func(ctx context.Context, cfg aws.Config, name string) (string, error)
	needsName bool
	// createTable, when not nil, makes what the driver stores in.
	createTable func(ctx context.Context, cfg aws.Config) error
}

// drivers holds every driver the program can run, by the id of its library (docs/packages.md).
var drivers = map[string]driverSpec{
	"key-awskms": {key: true, aws: kmsService, load: func(decode func(any) error) (loaded, error) {
		var s awskms.Settings
		if err := decode(&s); err != nil {
			return loaded{}, err
		}
		if err := s.Check(); err != nil {
			return loaded{}, err
		}
		decls, err := s.Declarations()
		if err != nil {
			return loaded{}, err
		}
		return loaded{
			material: awskms.BringsKeyMaterial(decls),
			open: func(_ context.Context, cfg aws.Config, log *slog.Logger) (service, error) {
				return awskms.Open(cfg, s, decls, log)
			},
		}, nil
	}},
	"store-dynamodb": {aws: ddbService, load: func(decode func(any) error) (loaded, error) {
		var s dynamodb.Settings
		if err := decode(&s); err != nil {
			return loaded{}, err
		}
		return loaded{
			open: func(ctx context.Context, cfg aws.Config, log *slog.Logger) (service, error) {
				return dynamodb.Open(ctx, cfg, s, log)
			},
			probe: func(ctx context.Context, cfg aws.Config, _ string) (string, error) {
				return "table ok", dynamodb.Probe(ctx, cfg, s)
			},
			createTable: func(ctx context.Context, cfg aws.Config) error { return dynamodb.CreateTable(ctx, cfg, s) },
		}, s.Check()
	}},
	"source-appconfig": {aws: cfgService, load: func(decode func(any) error) (loaded, error) {
		var s appconfig.Settings
		if err := decode(&s); err != nil {
			return loaded{}, err
		}
		return loaded{
			open: func(_ context.Context, cfg aws.Config, log *slog.Logger) (service, error) {
				return appconfig.Open(cfg, s, log)
			},
			probe: func(ctx context.Context, cfg aws.Config, name string) (string, error) {
				svc, err := appconfig.Open(cfg, s, nil)
				if err != nil {
					return "", err
				}
				return svc.Probe(ctx, name)
			},
			needsName: true,
		}, s.Check()
	}},
	"source-ssm": {aws: ssmService, load: func(decode func(any) error) (loaded, error) {
		var s ssm.Settings
		if err := decode(&s); err != nil {
			return loaded{}, err
		}
		return loaded{
			open: func(_ context.Context, cfg aws.Config, log *slog.Logger) (service, error) {
				return ssm.Open(cfg, s, log)
			},
			probe: func(ctx context.Context, cfg aws.Config, name string) (string, error) {
				svc, err := ssm.Open(cfg, s, nil)
				if err != nil {
					return "", err
				}
				return svc.Probe(ctx, name)
			},
			needsName: true,
		}, s.Check()
	}},
	"blob-s3": {aws: s3Service, load: func(decode func(any) error) (loaded, error) {
		var s s3.Settings
		if err := decode(&s); err != nil {
			return loaded{}, err
		}
		return loaded{
			readMax: s3.ReadMaxBytes,
			open: func(_ context.Context, cfg aws.Config, log *slog.Logger) (service, error) {
				return s3.Open(cfg, s, log)
			},
		}, s.Check()
	}},
	"largefile-s3": {aws: s3Service, load: func(decode func(any) error) (loaded, error) {
		var s largefiles3.Settings
		if err := decode(&s); err != nil {
			return loaded{}, err
		}
		return loaded{
			deletes: s.AllowDelete,
			open: func(_ context.Context, cfg aws.Config, log *slog.Logger) (service, error) {
				return largefiles3.Open(cfg, s, log)
			},
		}, s.Check()
	}},
	"transport-sqs": {aws: sqsService, load: func(decode func(any) error) (loaded, error) {
		var s sqs.Settings
		if err := decode(&s); err != nil {
			return loaded{}, err
		}
		return loaded{
			open: func(_ context.Context, cfg aws.Config, log *slog.Logger) (service, error) {
				return sqs.Open(cfg, s, log)
			},
		}, s.Check()
	}},
}

func driverIDs() []string { return slices.Sorted(maps.Keys(drivers)) }
