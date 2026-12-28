package sealed

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"
)

// A sealed file that the Sealer makes is one that the Opener takes; the entry needs its scope alone.
func TestASealedFileOfTheSealerOpens(t *testing.T) {
	s := startStand(t)
	f := program(t, s)
	f.settings["keys"] = map[string]any{"signing": map[string]any{"scope": "site-1.signing"}}
	f.write(t)
	x, err := NewSealer(f.path())
	if err != nil {
		t.Fatal(err)
	}
	octets := value("ES256", "id-new", 0)
	file, err := x.Seal(t.Context(), "signing", "ES256", octets)
	if err != nil {
		t.Fatal(err)
	}
	clean(t, string(file), f, base64.StdEncoding.EncodeToString(octets))
	var v sealedValue
	if err := json.Unmarshal(file, &v); err != nil {
		t.Fatal(err)
	}
	if v.Version != 1 || v.Algorithm != "ES256" || v.Purpose != "keys" || v.Scope != "site-1.signing" ||
		strings.Join(v.Address, "/") != "atoom.key.sealed.v1/site-1/signing/ES256" || len(v.Envelope) == 0 {
		t.Fatalf("%s", file)
	}
	if err := os.WriteFile(filepath.Join(f.dir, "new.json"), file, 0o600); err != nil {
		t.Fatal(err)
	}
	f.settings["keys"] = map[string]any{"signing": map[string]any{"scope": "site-1.signing", "file": "new.json", "keyId": "id-new"}}
	f.sealed = nil
	f.write(t)
	p, _ := opener(t, f, newClock(), func(o *Options) { o.Purposes = declared[1:] })
	keys, err := p.Open(t.Context())
	if err != nil || string(keys["signing"].Octets) != string(octets) {
		t.Fatalf("%v", err)
	}
}

func TestSealRefuses(t *testing.T) {
	s := startStand(t)
	f := program(t, s)
	x, err := NewSealer(f.path())
	if err != nil {
		t.Fatal(err)
	}
	octets := value("ES256", "id", 0)
	for name, c := range map[string]struct {
		key, algorithm, want string
		octets               []byte
	}{
		"no entry":                  {"other", "ES256", "needs an entry", octets},
		"a name that is not one":    {"Root", "ES256", "not a name", octets},
		"an algorithm that is none": {"root", "HS256", "not a name", octets},
		"nothing":                   {"root", "ROOT", "nothing to seal", nil},
		"over the size":             {"root", "ROOT", "over service.maxRequestBytes", make([]byte, DefaultMaxRequestBytes)},
	} {
		if _, err := x.Seal(t.Context(), c.key, c.algorithm, c.octets); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	s.next(says(connect.CodePermissionDenied, "rule"))
	_, err = x.Seal(t.Context(), "root", "ROOT", octets)
	if err == nil || !strings.Contains(err.Error(), "permission_denied, rule") {
		t.Errorf("%v", err)
	}
	clean(t, err.Error(), f)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := x.Seal(ctx, "root", "ROOT", octets); !errors.Is(err, context.Canceled) {
		t.Errorf("%v", err)
	}
	if s.seals != 1 {
		t.Errorf("%d calls of Seal", s.seals)
	}
	f.key("signing")["scope"] = f.key("root")["scope"]
	f.write(t)
	x, err = NewSealer(f.path())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := x.Seal(t.Context(), "root", "ROOT", octets); err == nil || !strings.Contains(err.Error(), "scope of its own") {
		t.Errorf("one scope for two keys: %v", err)
	}
}
