package ssm_test

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"

	"atoom.id/source/ssm"
)

func TestSettings(t *testing.T) {
	good := ssm.Settings{Path: "/a/b", Parameters: map[string]string{"boundary": "/x"}}
	for _, s := range []ssm.Settings{{}, good} {
		if err := s.Check(); err != nil {
			t.Fatal(err)
		}
	}
	for name, s := range map[string]ssm.Settings{
		"a relative path":      {Path: "a"},
		"a bad parameter name": {Parameters: map[string]string{"A B": "/x"}},
	} {
		if err := s.Check(); err == nil {
			t.Errorf("%s: passed", name)
		}
	}
	if _, err := ssm.Open(aws.Config{Region: "eu-west-1"}, good, nil); err != nil {
		t.Fatal(err)
	}
}
