package appconfig_test

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"

	"atoom.id/source/appconfig"
)

func TestSettings(t *testing.T) {
	good := appconfig.Settings{Application: "a", Environment: "e", Profiles: map[string]string{"boundary": "p"}, PollInterval: "30s"}
	if err := good.Check(); err != nil {
		t.Fatal(err)
	}
	for name, s := range map[string]appconfig.Settings{
		"no application":     {Environment: "e"},
		"a bad duration":     {Application: "a", Environment: "e", PollInterval: "often"},
		"a short poll":       {Application: "a", Environment: "e", PollInterval: "1s"},
		"a negative poll":    {Application: "a", Environment: "e", PollInterval: "-1s"},
		"a bad profile name": {Application: "a", Environment: "e", Profiles: map[string]string{"A B": "p"}},
	} {
		if err := s.Check(); err == nil {
			t.Errorf("%s: passed", name)
		}
	}
	if _, err := appconfig.Open(aws.Config{Region: "eu-west-1"}, good, nil); err != nil {
		t.Fatal(err)
	}
}
