package atoomaws

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/config"

	"atoom.id/socket"
)

// For every driver: an override in the environment is seen and refused when the instance gives no endpoint, and an instance's
// endpoint stands over it on the client that the driver makes.
func TestTheEndpointOfAnInstanceIsTheSettings(t *testing.T) {
	const own, other = "https://own.example", "https://elsewhere.example"
	for id, d := range drivers {
		for _, variable := range []string{"AWS_ENDPOINT_URL_" + d.aws.env, "AWS_ENDPOINT_URL"} {
			t.Run(id+" "+variable, func(t *testing.T) {
				t.Setenv(variable, other)
				cfg, err := config.LoadDefaultConfig(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				// The SDK sees the variable under the name that the program looks for.
				if e := d.aws.endpoint(cfg); e == nil || *e != other {
					t.Fatalf("the SDK's endpoint is %v", e)
				}
				err = refuseOverride(cfg, d.aws)
				if err == nil || !strings.Contains(err.Error(), "variable "+variable+" ") {
					t.Fatalf("refused with %v", err)
				}
				pinEndpoint(&cfg, own)
				if e := d.aws.endpoint(cfg); e == nil || *e != own {
					t.Errorf("the client's endpoint is %v, not the settings'", e)
				}
			})
		}
	}
}

// Through the program: with an override and no endpoint nothing starts, with status 2 and the variable named; with an endpoint the
// calls go there and not to the override.
func TestAnEndpointFromOutsideTheSettings(t *testing.T) {
	mine, mineURL := store(t, "mine")
	theirs, theirsURL := store(t, "theirs")
	socketPath := filepath.Join(shortDir(t), "s")

	t.Setenv("AWS_ENDPOINT_URL_SSM", theirsURL)
	bare := write(t, "c", fmt.Sprintf(`{"drivers":[{"name":"a","driver":"source-ssm","socket":%q}]}`, socketPath))
	for _, args := range [][]string{{"serve", "--config", bare}, {"probe", "--config", bare, "--instance", "a", "--name", "boundary"}} {
		if code, _, errb := invoke(args...); code != 2 || !strings.Contains(errb, "AWS_ENDPOINT_URL_SSM") {
			t.Errorf("%s: %d %q", args[0], code, errb)
		}
	}
	// check reads the file alone: it runs where the environment is not the service's.
	if code, _, errb := invoke("check", "--config", bare); code != 0 {
		t.Errorf("check: %d %q", code, errb)
	}

	running(t, write(t, "c", fmt.Sprintf(`{"drivers":[{"name":"a","driver":"source-ssm","socket":%q,"endpoint":%q}]}`, socketPath, mineURL)))
	got, err := read(t, socket.Client(socketPath), "http://source")
	if err != nil || got != "mine" || len(mine.auth) != 1 || len(theirs.auth) != 0 {
		t.Errorf("%q %v; asked the settings' %d times and the variable's %d", got, err, len(mine.auth), len(theirs.auth))
	}
}

// A services section of the SDK's shared config file is an override too.
func TestAServicesSectionIsRefused(t *testing.T) {
	t.Setenv("AWS_CONFIG_FILE", write(t, "config", "[default]\nservices = here\n\n[services here]\nssm =\n  endpoint_url = https://elsewhere.example\n"))
	path := write(t, "c", fmt.Sprintf(`{"drivers":[{"name":"a","driver":"source-ssm","socket":%q}]}`, filepath.Join(shortDir(t), "s")))
	if code, _, errb := invoke("serve", "--config", path); code != 2 || !strings.Contains(errb, "services section") {
		t.Errorf("%d %q", code, errb)
	}
}
