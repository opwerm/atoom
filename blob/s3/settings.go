package s3

import (
	"log/slog"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
)

// Settings are the settings of the driver as a configuration file holds them, for a program that runs it from one (atoom-aws): the
// json tags are the keys.
type Settings struct {
	// Bucket, Prefix and Pointers are the fields of Options of the same names.
	Bucket   string   `json:"bucket"`
	Prefix   string   `json:"prefix"`
	Pointers []string `json:"pointers"`
	// PathStyle addresses the bucket in the path rather than the host name (a server of S3's protocol on one host).
	PathStyle bool `json:"pathStyle"`
	// SSEKMSKeyID is Options.SSEKMSKeyID.
	SSEKMSKeyID string `json:"sseKmsKeyId"`
}

// ReadMaxBytes is the read limit of a server of this driver: an object is at most ObjectMax bytes, above the default read limit of a
// socket. A write of one is a message of that size and a path, and one just over the bound still reaches the driver, which refuses it
// as bound (a message beyond this read limit is resource_exhausted at the server).
const ReadMaxBytes = ObjectMax + 1<<20

// ClientOptions are the options of the S3 client the driver is run with. The SDK's own checksums are used only where S3 requires them:
// the body goes plain, so that a server of S3's protocol that does not take chunked trailers serves it too. The driver puts the
// SHA-256 of each write in a header itself; the port's own tag is the SHA-384 of the bytes either way. The SDK's retries stay as
// configured: the driver makes each conditional write one attempt itself, and a read may retry.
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
	_, err := New(s.options(uncalled{}, nil))
	return err
}

func (s Settings) options(api API, log *slog.Logger) Options {
	return Options{S3: api, Bucket: s.Bucket, Prefix: s.Prefix, Pointers: s.Pointers, SSEKMSKeyID: s.SSEKMSKeyID, Logger: log}
}

// Open makes the driver from settings and an AWS configuration: its region, credentials and endpoint are those of cfg. It calls
// nothing. log is the driver's Options.Logger. A server of the driver takes ReadMaxBytes.
func Open(cfg aws.Config, s Settings, log *slog.Logger) (*Service, error) {
	return New(s.options(awss3.NewFromConfig(cfg, ClientOptions(s.PathStyle)), log))
}
