package sealed

import (
	"bytes"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"time"

	"atoom.id/strictjson"
)

// DefaultMaxRequestBytes is the largest request to the service when the settings name no other: the sealed values of a usual start are
// a few kilobytes.
const DefaultMaxRequestBytes = 64 << 10

const (
	// maxFileBytes is the most that is read of a settings file or a sealed file.
	maxFileBytes = 1 << 20
	// maxKeys is the most keys of one process: the items of one Open of the contract.
	maxKeys = 64
	// maxPart is the longest part of an address that the seal block takes.
	maxPart = 1024
	// fileVersion and addressForm are the form of a sealed file: the version of the file, and the first part of the address of its value.
	fileVersion = 1
	addressForm = "atoom.key.sealed.v1"
)

var scopeForm = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// settings is the settings file of a program: what must not lie with the sealed values.
type settings struct {
	Installation string                 `json:"installation"`
	Service      service                `json:"service"`
	Keys         map[string]keySettings `json:"keys"`
	MaxWait      string                 `json:"maxWait"`

	maxWait time.Duration
	dir     string // of the settings file: relative paths start here
}

type service struct {
	Address         string `json:"address"`
	ServerName      string `json:"serverName"`
	CAFile          string `json:"caFile"`
	TokenFile       string `json:"tokenFile"`
	CertFile        string `json:"certFile"`
	KeyFile         string `json:"keyFile"`
	Audience        string `json:"audience"`
	Purpose         string `json:"purpose"`
	MaxRequestBytes int    `json:"maxRequestBytes"`
}

type keySettings struct {
	File        string `json:"file"`
	Scope       string `json:"scope"`
	KeyID       string `json:"keyId"`
	RootVersion uint32 `json:"rootVersion"`
}

// The members of the two files, spelt exactly (record 0058).
var (
	settingsMembers = []string{"installation", "service", "keys", "maxWait"}
	serviceMembers  = []string{"address", "serverName", "caFile", "tokenFile", "certFile", "keyFile", "audience", "purpose", "maxRequestBytes"}
	keyMembers      = []string{"file", "scope", "keyId", "rootVersion"}
	sealedMembers   = []string{"version", "algorithm", "purpose", "scope", "address", "envelope"}
)

// sealedValue is the file of one sealed key. It is not secret.
type sealedValue struct {
	Version   int      `json:"version"`
	Algorithm string   `json:"algorithm"`
	Purpose   string   `json:"purpose"`
	Scope     string   `json:"scope"`
	Address   []string `json:"address"`
	Envelope  []byte   `json:"envelope"`
}

// readSettings reads and checks a settings file, but for its keys: what each entry must hold depends on what is done with it. No error
// holds a path or a value of the file.
func readSettings(path string) (*settings, error) {
	s := &settings{}
	err := readStrict(path, s, func(o *strictjson.Object) bool {
		if !o.Only(settingsMembers...) || !onlyIn(o, "service", serviceMembers) {
			return false
		}
		v, _ := o.Get("keys")
		keys, _ := v.(*strictjson.Object)
		if keys == nil {
			return true
		}
		return !slices.ContainsFunc(keys.Keys, func(name string) bool { return !onlyIn(keys, name, keyMembers) })
	})
	if err != nil {
		return nil, fmt.Errorf("sealed: the settings file: %w", err)
	}
	s.dir = filepath.Dir(path)
	svc := &s.Service
	svc.CAFile, svc.TokenFile = s.resolve(svc.CAFile), s.resolve(svc.TokenFile)
	svc.CertFile, svc.KeyFile = s.resolve(svc.CertFile), s.resolve(svc.KeyFile)
	if svc.MaxRequestBytes == 0 {
		svc.MaxRequestBytes = DefaultMaxRequestBytes
	}
	bad := func(what string) (*settings, error) { return nil, fmt.Errorf("sealed: the settings file: %s", what) }
	_, _, addressErr := net.SplitHostPort(svc.Address)
	switch {
	case s.Installation == "" || len(s.Installation) > maxPart:
		return bad("installation: 1 to 1024 bytes are needed")
	case addressErr != nil:
		return bad("service.address: not host:port")
	case svc.CAFile == "":
		return bad("service.caFile is missing")
	case (svc.CertFile == "") != (svc.KeyFile == ""):
		return bad("service.certFile and service.keyFile come together")
	case svc.TokenFile == "" && svc.CertFile == "":
		return bad("service.tokenFile is missing, and there is no client certificate")
	case svc.TokenFile == "" && svc.Audience != "":
		return bad("service.audience: there is no token to have it")
	case svc.Purpose == "":
		return bad("service.purpose is missing")
	case svc.MaxRequestBytes < 0:
		return bad("service.maxRequestBytes is negative")
	}
	if s.MaxWait != "" {
		d, err := time.ParseDuration(s.MaxWait)
		if err != nil || d < 0 {
			return bad("maxWait: not a duration such as 5m, or 0s for no end")
		}
		s.maxWait = d
	}
	// The CA file is read here too, so that a wrong one has a message of its own.
	ca, err := os.ReadFile(svc.CAFile)
	if err != nil || !x509.NewCertPool().AppendCertsFromPEM(ca) {
		return bad("service.caFile cannot be read, or holds no certificate")
	}
	return s, nil
}

// resolve makes a relative path of the settings one from the directory of the settings file.
func (s *settings) resolve(path string) string {
	if path == "" || filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(s.dir, path)
}

// sealedFile reads the sealed file of the key name and checks it against what the program expects, before anything is sent.
func (s *settings) sealedFile(name, algorithm string) (*sealedValue, error) {
	k := s.Keys[name]
	bad := func(what string) (*sealedValue, error) {
		return nil, fmt.Errorf("sealed: the sealed file of key %q: %s", name, what)
	}
	v := &sealedValue{}
	err := readStrict(s.resolve(k.File), v, func(o *strictjson.Object) bool { return o.Only(sealedMembers...) })
	if err != nil {
		return bad(err.Error())
	}
	switch {
	case v.Version != fileVersion:
		return bad("not version 1")
	case len(v.Address) != 4 || v.Address[0] != addressForm:
		return bad("its address is not of the form of a sealed key")
	case v.Address[1] != s.Installation:
		return bad("it is of another installation")
	case v.Address[2] != name:
		return bad("it is of another key")
	case v.Algorithm != algorithm || v.Address[3] != algorithm:
		return bad("it is of another algorithm than the declared one")
	case v.Scope != k.Scope:
		return bad("its scope is not the one of the settings")
	case v.Purpose != s.Service.Purpose:
		return bad("its purpose is not the one of the settings")
	case len(v.Envelope) == 0:
		return bad("it holds no envelope")
	}
	return v, nil
}

// readStrict reads one JSON object under the strict profile of a configuration document (record 0058) into v: no member twice, every
// member spelt exactly and known. No error holds the path or a byte of the file.
func readStrict(path string, v any, members func(*strictjson.Object) bool) error {
	if path == "" {
		return errors.New("no file is named")
	}
	f, err := os.Open(path) //nolint:gosec // the path is the operator's own setting
	if err != nil {
		return errors.New("cannot be read")
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, maxFileBytes+1))
	switch {
	case err != nil:
		return errors.New("cannot be read")
	case len(raw) > maxFileBytes:
		return errors.New("larger than 1 MiB")
	}
	o, ok := strictjson.ParseObject(raw)
	if !ok {
		return errors.New("not one JSON object, or a member twice")
	}
	if !members(o) {
		return errors.New("an unknown member (a name matches exactly)")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return errors.New("a member of the wrong type")
	}
	return nil
}

// onlyIn reports whether the member name of o, when it is an object, has no other members than names.
func onlyIn(o *strictjson.Object, name string, names []string) bool {
	v, _ := o.Get(name)
	m, ok := v.(*strictjson.Object)
	return !ok || m.Only(names...)
}
