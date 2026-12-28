package sealed

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"atoom.id/key/purpose"
)

// Row 7 of the table of record 0092, section 4, and the checks before anything is sent: a program that these refuse does not start.
func TestNewStopsBeforeAnythingIsSent(t *testing.T) {
	s := startStand(t)
	address := func(f *files, i int, part string) { f.sealed["root"]["address"].([]string)[i] = part }
	for _, c := range []struct {
		name, want string
		change     func(f *files)
	}{
		{"no CA file", "service.caFile", func(f *files) { f.service()["caFile"] = "none.pem" }},
		{"a CA file with no certificate", "service.caFile", func(f *files) { f.service()["caFile"] = "token" }},
		{"a certificate without a key", "come together", func(f *files) { f.service()["certFile"] = "c" }},
		{"a certificate that is not there", "service.certFile", func(f *files) { f.service()["certFile"], f.service()["keyFile"] = "c", "k" }},
		{"no token", "service.tokenFile", func(f *files) { delete(f.service(), "tokenFile") }},
		{"an audience and no token", "service.audience", func(f *files) {
			delete(f.service(), "tokenFile")
			f.service()["audience"], f.service()["certFile"], f.service()["keyFile"] = "a", "c", "k"
		}},
		{"no purpose", "service.purpose", func(f *files) { delete(f.service(), "purpose") }},
		{"no installation", "installation", func(f *files) { delete(f.settings, "installation") }},
		{"an address with no port", "service.address", func(f *files) { f.service()["address"] = "seal" }},
		{"a negative size", "maxRequestBytes", func(f *files) { f.service()["maxRequestBytes"] = -1 }},
		{"a wait that is not a duration", "maxWait", func(f *files) { f.settings["maxWait"] = "5" }},
		{"a negative wait", "maxWait", func(f *files) { f.settings["maxWait"] = "-5m" }},
		{"an unknown member", "unknown member", func(f *files) { f.settings["insecure"] = true }},
		{"an unknown member of the service", "unknown member", func(f *files) { f.service()["skipVerify"] = true }},
		{"a member in another case", "unknown member", func(f *files) { f.service()["CAFile"] = "x" }},
		{"an unknown member of a key", "unknown member", func(f *files) { f.key("root")["octets"] = "x" }},
		{"a member of the wrong type", "wrong type", func(f *files) { f.key("root")["rootVersion"] = "2" }},
		{"a key with no entry", "never made", func(f *files) { delete(f.settings["keys"].(map[string]any), "root") }},
		{"no scope", "scope", func(f *files) { delete(f.key("root"), "scope") }},
		{"a scope that is not one", "scope", func(f *files) { f.key("root")["scope"] = "a/b" }},
		{"a scope too long", "scope", func(f *files) { f.key("root")["scope"] = strings.Repeat("a", 129) }},
		{"one scope for two keys", "scope of its own", func(f *files) { f.key("signing")["scope"] = f.key("root")["scope"] }},
		{"no file", "file is missing", func(f *files) { delete(f.key("root"), "file") }},
		{"no keyId", "keyId", func(f *files) { delete(f.key("root"), "keyId") }},
		{"a root with no version", "rootVersion", func(f *files) { delete(f.key("root"), "rootVersion") }},
		{"a version on a key that is no root", "rootVersion", func(f *files) { f.key("signing")["rootVersion"] = 1 }},
		{"a sealed file that is not there", `sealed file of key "root": cannot be read`, func(f *files) { f.key("root")["file"] = "none.json" }},
		{"a sealed file of version 2", "not version 1", func(f *files) { f.sealed["root"]["version"] = 2 }},
		{"an unknown member of a sealed file", "unknown member", func(f *files) { f.sealed["root"]["plaintext"] = "x" }},
		{"an address of another form", "not of the form", func(f *files) { address(f, 0, "atoom.key.sealed.v2") }},
		{"a shorter address", "not of the form", func(f *files) { f.sealed["root"]["address"] = []string{addressForm, "site-1", "root"} }},
		{"another installation", "another installation", func(f *files) { address(f, 1, "site-2") }},
		{"the file of another key", "another key", func(f *files) { address(f, 2, "signing") }},
		{"another algorithm in the address", "another algorithm", func(f *files) { address(f, 3, "ES256") }},
		{"another algorithm in the file", "another algorithm", func(f *files) { f.sealed["root"]["algorithm"] = "ES256" }},
		{"another scope", "its scope", func(f *files) { f.sealed["root"]["scope"] = "site-1.other" }},
		{"another purpose", "its purpose", func(f *files) { f.sealed["root"]["purpose"] = "other" }},
		{"no envelope", "no envelope", func(f *files) { delete(f.sealed["root"], "envelope") }},
		{"a request over the size", "over service.maxRequestBytes (100)", func(f *files) { f.service()["maxRequestBytes"] = 100 }},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := program(t, s)
			c.change(f)
			f.write(t)
			p, err := New(Options{Settings: f.path(), Purposes: declared, Identify: identify})
			if err == nil || p != nil {
				t.Fatal("it was taken")
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("%v, want %q", err, c.want)
			}
			clean(t, err.Error(), f)
		})
	}
	if s.calls() != 0 {
		t.Errorf("%d calls", s.calls())
	}
}

func TestTheSettingsFileIsStrict(t *testing.T) {
	s := startStand(t)
	for name, content := range map[string]string{
		"a member twice":   `{"installation":"a","installation":"b"}`,
		"two objects":      `{}{}`,
		"not an object":    `[]`,
		"too large":        `{"installation":"` + strings.Repeat("a", maxFileBytes) + `"}`,
		"not there at all": "",
	} {
		f := program(t, s)
		if content == "" {
			if err := os.Remove(f.path()); err != nil {
				t.Fatal(err)
			}
		} else if err := os.WriteFile(f.path(), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := New(Options{Settings: f.path(), Purposes: declared, Identify: identify})
		if err == nil || !strings.Contains(err.Error(), "settings file") {
			t.Errorf("%s: %v", name, err)
			continue
		}
		clean(t, err.Error(), f)
	}
}

// The size is that of the request as it is sent: one byte less is refused, and the exact size is taken.
func TestTheRequestSizeIsExact(t *testing.T) {
	s := startStand(t)
	f := program(t, s)
	p, _ := opener(t, f, newClock())
	size := proto.Size(p.request)
	f.service()["maxRequestBytes"] = size
	f.write(t)
	p, _ = opener(t, f, newClock())
	if _, err := p.Open(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.service()["maxRequestBytes"] = size - 1
	f.write(t)
	if _, err := New(Options{Settings: f.path(), Purposes: declared, Identify: identify}); err == nil {
		t.Fatal("over the size was taken")
	}
}

// A process opens the keys of its own declaration and no other, at most 64.
func TestTheDeclarationSaysWhichKeysAreOpened(t *testing.T) {
	s := startStand(t)
	f := program(t, s)
	f.key("signing")["file"] = "none.json" // not read by a job that declares the root alone
	f.write(t)
	p, _ := opener(t, f, newClock(), func(o *Options) { o.Purposes = declared[:1] })
	keys, err := p.Open(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 1 || keys["root"].KeyID != "id-root" || len(s.last.GetItems()) != 1 {
		t.Fatalf("%v", keys)
	}
	var many []purpose.Declaration
	for i := range 65 {
		many = append(many, purpose.Declaration{Name: fmt.Sprintf("k%d", i), Algorithm: purpose.ES256, Operations: []purpose.Operation{purpose.Sign}})
	}
	for name, o := range map[string]Options{
		"65 keys":           {Settings: f.path(), Purposes: many, Identify: identify},
		"no keys":           {Settings: f.path(), Identify: identify},
		"no identify":       {Settings: f.path(), Purposes: declared},
		"no settings":       {Settings: filepath.Join(f.dir, "none"), Purposes: declared, Identify: identify},
		"not a declaration": {Settings: f.path(), Purposes: []purpose.Declaration{{Name: "A"}}, Identify: identify},
	} {
		if _, err := New(o); err == nil {
			t.Errorf("%s: taken", name)
		}
	}
}
