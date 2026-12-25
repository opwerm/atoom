package atoomaws

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/appconfigdata"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/sts"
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

// refuseOverride refuses a service that the instance gives no endpoint of its own when the SDK would take one from elsewhere. member
// is the member of the instance that would give it.
func refuseOverride(cfg aws.Config, s awsService, member string) error {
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
	return fmt.Errorf("%w: %s sets the endpoint of %s, and the instance gives none: set %q in the instance, or remove the override",
		errEndpointOverride, from, s.env, member)
}

// STS is called for assumeRole, and by the SDK's own credential chain for a web identity or a profile with a role. It is held to the
// same rule, with the member stsEndpoint.
var stsService = awsService{"STS", func(c aws.Config) *string { return sts.NewFromConfig(c).Options().BaseEndpoint }}

// callsSTS says whether an instance with this configuration can call STS. It errs on the side of yes: a web identity or a profile's
// role counts although static keys of the environment would come before it.
func callsSTS(in *instance, cfg aws.Config) bool {
	if in.AssumeRole != "" {
		return true
	}
	for _, source := range cfg.ConfigSources {
		switch s := source.(type) {
		case config.EnvConfig:
			if s.WebIdentityTokenFilePath != "" {
				return true
			}
		case config.SharedConfig:
			for p := &s; p != nil; p = p.Source {
				if p.WebIdentityTokenFile != "" || p.RoleARN != "" {
					return true
				}
			}
		}
	}
	return false
}

// atSTS sends one call of STS to endpoint: an option of the call comes after everything that the client took from elsewhere.
func atSTS(endpoint string) func(*sts.Options) {
	return func(o *sts.Options) { o.BaseEndpoint = aws.String(endpoint) }
}

type pinnedAssumeRole struct {
	stscreds.AssumeRoleAPIClient
	endpoint string
}

func (p pinnedAssumeRole) AssumeRole(ctx context.Context, in *sts.AssumeRoleInput, opts ...func(*sts.Options)) (*sts.AssumeRoleOutput, error) {
	return p.AssumeRoleAPIClient.AssumeRole(ctx, in, append(opts, atSTS(p.endpoint))...)
}

type pinnedWebIdentity struct {
	stscreds.AssumeRoleWithWebIdentityAPIClient
	endpoint string
}

func (p pinnedWebIdentity) AssumeRoleWithWebIdentity(ctx context.Context, in *sts.AssumeRoleWithWebIdentityInput, opts ...func(*sts.Options)) (*sts.AssumeRoleWithWebIdentityOutput, error) {
	return p.AssumeRoleWithWebIdentityAPIClient.AssumeRoleWithWebIdentity(ctx, in, append(opts, atSTS(p.endpoint))...)
}

// pinSTSOfTheChain holds the calls of STS that the SDK's credential chain makes to endpoint. The SDK makes those clients itself and
// then applies these options to them; the client is wrapped, so that it keeps the credentials that the chain gave it.
func pinSTSOfTheChain(endpoint string) []func(*config.LoadOptions) error {
	return []func(*config.LoadOptions) error{
		config.WithAssumeRoleCredentialOptions(func(o *stscreds.AssumeRoleOptions) {
			if o.Client != nil {
				o.Client = pinnedAssumeRole{o.Client, endpoint}
			}
		}),
		config.WithWebIdentityRoleCredentialOptions(func(o *stscreds.WebIdentityRoleOptions) {
			if o.Client != nil {
				o.Client = pinnedWebIdentity{o.Client, endpoint}
			}
		}),
	}
}

// checkEndpoint takes an https URL, or an http URL of this machine: a request is signed, and its answer can be key material.
func checkEndpoint(member, endpoint string) error {
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil {
		return fmt.Errorf("%s is an https URL with no user", member)
	}
	if u.Scheme == "http" {
		host := u.Hostname()
		if ip := net.ParseIP(host); !strings.EqualFold(host, "localhost") && (ip == nil || !ip.IsLoopback()) {
			return fmt.Errorf("%s is http only for a loopback address (localhost, 127.0.0.1, ::1): use https", member)
		}
	}
	return nil
}
