package s3_test

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"

	"atoom.id/blob/s3"
)

func TestSettings(t *testing.T) {
	good := s3.Settings{Bucket: "example", Prefix: "kit/", Pointers: []string{"head"}, PathStyle: true}
	if err := good.Check(); err != nil {
		t.Fatal(err)
	}
	for name, s := range map[string]s3.Settings{
		"no bucket":     {},
		"a bad prefix":  {Bucket: "example", Prefix: "kit"},
		"a bad pointer": {Bucket: "example", Pointers: []string{"a/b"}},
	} {
		if err := s.Check(); err == nil {
			t.Errorf("%s: passed", name)
		}
	}
	if _, err := s3.Open(aws.Config{Region: "eu-west-1"}, good, nil); err != nil {
		t.Fatal(err)
	}
	var o awss3.Options
	s3.ClientOptions(true)(&o)
	if !o.UsePathStyle || o.RequestChecksumCalculation != aws.RequestChecksumCalculationWhenRequired ||
		o.ResponseChecksumValidation != aws.ResponseChecksumValidationWhenRequired {
		t.Fatalf("client options: %+v", o)
	}
}
