package s3

import (
	"errors"
	"log/slog"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
)

// Settings are the settings of the driver as a configuration file holds them, for a program that runs it from one (atoom-aws): the
// json tags are the keys.
type Settings struct {
	// Bucket and Prefix are the fields of Options of the same names.
	Bucket string `json:"bucket"`
	Prefix string `json:"prefix"`
	// PathStyle addresses the bucket in the path rather than the host name (a server of S3's protocol on one host).
	PathStyle bool `json:"pathStyle"`
	// SSEKMSKeyID is Options.SSEKMSKeyID.
	SSEKMSKeyID string `json:"sseKmsKeyId"`
	// MaxFileBytes is Options.MaxFileBytes.
	MaxFileBytes int64 `json:"maxFileBytes"`
	// MaxUploadBytes is Options.MaxUploadBytes.
	MaxUploadBytes int64 `json:"maxUploadBytes"`
	// Pieces is Options.Pieces: absent is on, and off with unversioned.
	Pieces *bool `json:"pieces"`
	// AllowDelete says that the program serves the delete service too ([Driver.DeleteHandler]). Off by default.
	AllowDelete bool `json:"allowDelete"`
	// Unversioned is Options.Unversioned.
	Unversioned bool `json:"unversioned"`
	// UploadIdle, UploadMax and DownloadIdle are those of Options.Limits, as Go durations ("30s", "6h"); empty is the default.
	UploadIdle   string `json:"uploadIdle"`
	UploadMax    string `json:"uploadMax"`
	DownloadIdle string `json:"downloadIdle"`
}

// ClientOptions are the options of the S3 client the driver is run with. The SDK's own checksums are used only where S3 requires
// them: the body goes plain, so that a server of S3's protocol that does not take chunked trailers serves it too. The driver puts
// the SHA-256 of each write in a header itself.
func ClientOptions(pathStyle bool) func(*awss3.Options) {
	return func(o *awss3.Options) {
		o.UsePathStyle = pathStyle
		o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
		o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
	}
}

// uncalled stands in for the client while settings are checked; it is never called.
type uncalled struct{ API }

// Check says what is wrong with the settings. It makes no client and calls nothing.
func (s Settings) Check() error {
	o, err := s.options(uncalled{}, nil)
	if err != nil {
		return err
	}
	_, err = New(o)
	return err
}

func (s Settings) options(api API, log *slog.Logger) (Options, error) {
	o := Options{S3: api, Bucket: s.Bucket, Prefix: s.Prefix, SSEKMSKeyID: s.SSEKMSKeyID, MaxFileBytes: s.MaxFileBytes, MaxUploadBytes: s.MaxUploadBytes, Unversioned: s.Unversioned, Pieces: s.Pieces, Logger: log}
	for _, d := range []struct {
		name, value string
		into        *time.Duration
	}{
		{"uploadIdle", s.UploadIdle, &o.Limits.UploadIdle},
		{"uploadMax", s.UploadMax, &o.Limits.UploadMax},
		{"downloadIdle", s.DownloadIdle, &o.Limits.DownloadIdle},
	} {
		if d.value == "" {
			continue
		}
		v, err := time.ParseDuration(d.value)
		if err != nil || v < 0 {
			return o, errors.Join(ErrOptions, errors.New("s3: "+d.name+" is a duration such as 30s, not negative; 0 is the default"))
		}
		*d.into = v
	}
	return o, nil
}

// Open makes the driver from settings and an AWS configuration: its region, credentials and endpoint are those of cfg. It calls
// nothing. log is the driver's Options.Logger.
func Open(cfg aws.Config, s Settings, log *slog.Logger) (*Driver, error) {
	o, err := s.options(awss3.NewFromConfig(cfg, ClientOptions(s.PathStyle)), log)
	if err != nil {
		return nil, err
	}
	return New(o)
}
