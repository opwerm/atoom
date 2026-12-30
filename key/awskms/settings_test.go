package awskms_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"

	"atoom.id/key/awskms"
	"atoom.id/key/purpose"
)

func declare(t *testing.T, json string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "purposes.json")
	if err := os.WriteFile(path, []byte(json), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

const signingOnly = `{"purposes":[{"name":"proof","algorithm":"ES256","operations":["sign"]}]}`

func TestSettingsCheck(t *testing.T) {
	good := declare(t, signingOnly)
	if err := (awskms.Settings{Purposes: good}).Check(); err != nil {
		t.Fatal(err)
	}
	for name, s := range map[string]awskms.Settings{
		"no purposes":        {},
		"a file not there":   {Purposes: filepath.Join(t.TempDir(), "none")},
		"not a declaration":  {Purposes: declare(t, `{"purposes":[{"name":"x"}]}`)},
		"a bad alias prefix": {Purposes: good, AliasPrefix: "aws/x"},
	} {
		if err := s.Check(); err == nil {
			t.Errorf("%s: passed", name)
		}
	}
}

func TestOpenCallsNothingAndKnowsTheMaterial(t *testing.T) {
	s := awskms.Settings{Purposes: declare(t, `{"purposes":[{"name":"root","algorithm":"ROOT","operations":["decrypt"]}]}`)}
	decls, err := s.Declarations()
	if err != nil {
		t.Fatal(err)
	}
	if !awskms.BringsKeyMaterial(decls) {
		t.Fatal("a decrypting root brings no material")
	}
	if !awskms.BringsKeyMaterial([]purpose.Declaration{{Name: "d", Algorithm: purpose.ROOT, Operations: []purpose.Operation{purpose.DataKey}}}) {
		t.Fatal("a root with data_key brings no material")
	}
	signing, err := awskms.Settings{Purposes: declare(t, signingOnly)}.Declarations()
	if err != nil {
		t.Fatal(err)
	}
	if awskms.BringsKeyMaterial(signing) {
		t.Fatal("a signing key brings material")
	}
	if _, err := awskms.Open(aws.Config{Region: "eu-west-1"}, s, decls, nil); err != nil {
		t.Fatal(err)
	}
}
