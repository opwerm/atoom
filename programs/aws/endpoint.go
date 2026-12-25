package atoomaws

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/appconfigdata"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
)

// The endpoint of an instance's service is the settings file's (record 0072): the member endpoint, or the service's own address in
// the region. The SDK would also take one from the environment (AWS_ENDPOINT_URL, AWS_ENDPOINT_URL_<SERVICE>) and from its shared
// config file (endpoint_url, a services section), and applies those over aws.Config.BaseEndpoint. So a given endpoint is set on the
// client after the SDK's resolution, and without one an instance whose service has such an override does not start.

// awsService is the AWS service of a driver.
type awsService struct {
	// env is the name of the service in AWS_ENDPOINT_URL_<SERVICE>.
	env string
	// endpoint is the base endpoint that a client made from cfg would use; nil is the service's own.
	endpoint func(cfg aws.Config) *string
}

var (
	kmsService = awsService{"KMS", func(c aws.Config) *string { return kms.NewFromConfig(c).Options().BaseEndpoint }}
	ddbService = awsService{"DYNAMODB", func(c aws.Config) *string { return dynamodb.NewFromConfig(c).Options().BaseEndpoint }}
	s3Service  = awsService{"S3", func(c aws.Config) *string { return s3.NewFromConfig(c).Options().BaseEndpoint }}
	sqsService = awsService{"SQS", func(c aws.Config) *string { return sqs.NewFromConfig(c).Options().BaseEndpoint }}
	ssmService = awsService{"SSM", func(c aws.Config) *string { return ssm.NewFromConfig(c).Options().BaseEndpoint }}
	cfgService = awsService{"APPCONFIGDATA", func(c aws.Config) *string { return appconfigdata.NewFromConfig(c).Options().BaseEndpoint }}
)

// pinEndpoint makes endpoint the endpoint of every driver's client made from cfg. aws.Config.ServiceOptions run after the SDK has
// applied the environment and the shared files. A new service needs its case here (the test holds every driver to it).
func pinEndpoint(cfg *aws.Config, endpoint string) {
	cfg.BaseEndpoint = aws.String(endpoint)
	cfg.ServiceOptions = append(slices.Clone(cfg.ServiceOptions), func(_ string, options any) {
		e := aws.String(endpoint)
		switch o := options.(type) {
		case *kms.Options:
			o.BaseEndpoint = e
		case *dynamodb.Options:
			o.BaseEndpoint = e
		case *s3.Options:
			o.BaseEndpoint = e
		case *sqs.Options:
			o.BaseEndpoint = e
		case *ssm.Options:
			o.BaseEndpoint = e
		case *appconfigdata.Options:
			o.BaseEndpoint = e
		}
	})
}

// errEndpointOverride is an endpoint from outside the settings file: the configuration is refused (status 2).
var errEndpointOverride = errors.New("an endpoint from outside the settings file")

// refuseOverride refuses an instance with no endpoint of its own when the SDK would take one from elsewhere.
func refuseOverride(cfg aws.Config, s awsService) error {
	if s.endpoint(cfg) == nil {
		return nil
	}
	from := "the SDK's shared config file (endpoint_url or a services section)"
	for _, name := range []string{"AWS_ENDPOINT_URL_" + s.env, "AWS_ENDPOINT_URL"} {
		if os.Getenv(name) != "" {
			from = "the environment variable " + name
			break
		}
	}
	return fmt.Errorf("%w: %s sets the endpoint of this instance's service, and the instance gives none: "+
		"set \"endpoint\" in the instance, or remove the override", errEndpointOverride, from)
}

// checkEndpoint takes an https URL, or an http URL of this machine: a request is signed, and its answer can be key material.
func checkEndpoint(endpoint string) error {
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil {
		return errors.New("endpoint is an https URL with no user")
	}
	if u.Scheme == "http" {
		host := u.Hostname()
		if ip := net.ParseIP(host); !strings.EqualFold(host, "localhost") && (ip == nil || !ip.IsLoopback()) {
			return errors.New("endpoint is http only for a loopback address (localhost, 127.0.0.1, ::1): use https")
		}
	}
	return nil
}
