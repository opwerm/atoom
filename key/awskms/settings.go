package awskms

import (
	"fmt"
	"log/slog"
	"os"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"

	"atoom.id/key/purpose"
)

// Settings are the settings of the driver as a configuration file holds them, for a program that runs it from one (atoom-aws): the
// json tags are the keys. EntrySettings are those of the registry entry, which holds the declaration itself.
type Settings struct {
	// Purposes is the path of the JSON file in which the host declares its purposes (atoom.id/key/purpose). Required.
	Purposes string `json:"purposes"`
	// AliasPrefix and CreateKeys are the fields of Options of the same names.
	AliasPrefix string `json:"aliasPrefix"`
	CreateKeys  bool   `json:"createKeys"`
}

// Declarations reads the file of s.Purposes.
func (s Settings) Declarations() ([]purpose.Declaration, error) {
	if s.Purposes == "" {
		return nil, fmt.Errorf("awskms: the setting purposes is required: the file of the declared purposes")
	}
	return ReadPurposes(s.Purposes)
}

// ReadPurposes reads a declaration file and checks it, and returns the declarations. The error names the path and a word, never a
// value of the file.
func ReadPurposes(path string) ([]purpose.Declaration, error) {
	f, err := os.Open(path) //nolint:gosec // the path is the operator's
	if err != nil {
		return nil, fmt.Errorf("purposes: %s cannot be read", path)
	}
	defer func() { _ = f.Close() }()
	set, err := purpose.Parse(f)
	if err != nil {
		return nil, fmt.Errorf("purposes %s: %w", path, err)
	}
	return set.List(), nil
}

// BringsKeyMaterial says whether the declaration lets a call carry key material in the clear through the process that runs the driver:
// a ROOT purpose that allows decrypt, encrypt or data_key (Decrypt and GenerateDataKey answer working keys, Encrypt takes them), or any purpose
// that allows agree (Ecdh is DeriveSharedSecret, which answers the raw ECDH shared secret, from which the host derives its keys). A
// signature is not a secret, so a declaration of signing keys only brings none, and neither does a key that allows no operation. A
// process that runs such a declaration hardens itself before it makes its client (records 0049 and 0055).
func BringsKeyMaterial(decls []purpose.Declaration) bool {
	for _, d := range decls {
		if d.Allows(purpose.Agree) {
			return true
		}
		if d.Algorithm == purpose.ROOT && (d.Allows(purpose.Decrypt) || d.Allows(purpose.Encrypt) || d.Allows(purpose.DataKey)) {
			return true
		}
	}
	return false
}

// uncalled stands in for the client while settings are checked; it is never called.
type uncalled struct{ API }

// Check says what is wrong with the settings, the declaration file included. It makes no client and calls nothing.
func (s Settings) Check() error {
	decls, err := s.Declarations()
	if err != nil {
		return err
	}
	_, err = New(s.options(uncalled{}, decls, nil))
	return err
}

func (s Settings) options(api API, decls []purpose.Declaration, log *slog.Logger) Options {
	return Options{KMS: api, Purposes: decls, AliasPrefix: s.AliasPrefix, CreateKeys: s.CreateKeys, Logger: log}
}

// Open makes the driver from settings and an AWS configuration: its region, credentials and endpoint are those of cfg. It calls
// nothing. The declarations are the ones the caller read with s.Declarations, so that what was judged is what is served. log is the
// driver's Options.Logger.
func Open(cfg awssdk.Config, s Settings, decls []purpose.Declaration, log *slog.Logger) (*Service, error) {
	return New(s.options(kms.NewFromConfig(cfg), decls, log))
}
