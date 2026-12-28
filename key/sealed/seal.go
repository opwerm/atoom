package sealed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
	"atoom.id/blocks/seal/gen/atoom/seal/v1alpha1/sealv1alpha1connect"
	"atoom.id/key/purpose"
)

// Sealer makes sealed files: the step of its own in which keys are made and changed (record 0092, section 5). It needs the right to
// seal at the service and no right to open. A start never uses it.
type Sealer struct {
	s      *settings
	http   *http.Client
	client sealv1alpha1connect.SealServiceClient
}

// NewSealer reads the settings file. Of the entry of a key it needs the scope alone: a new key has no file and no keyId yet.
func NewSealer(settingsFile string) (*Sealer, error) {
	s, err := readSettings(settingsFile)
	if err != nil {
		return nil, err
	}
	hc, client, err := dial(s)
	if err != nil {
		return nil, err
	}
	return &Sealer{s: s, http: hc, client: client}, nil
}

// Seal seals the octets of the key name, of an algorithm of the port, and returns the content of its sealed file, which is not secret.
// It makes one call and does not wait. The octets stay as they are: the caller clears them.
func (x *Sealer) Seal(ctx context.Context, name, algorithm string, octets []byte) ([]byte, error) {
	operations := []purpose.Operation{purpose.Sign}
	switch algorithm {
	case purpose.ECDHP384:
		operations = []purpose.Operation{purpose.Agree}
	case purpose.ROOT:
		operations = []purpose.Operation{purpose.Encrypt, purpose.Decrypt}
	}
	// The name and the algorithm are held to the rules of a declaration, so that no file is made that no program can take.
	if _, err := purpose.New([]purpose.Declaration{{Name: name, Algorithm: algorithm, Operations: operations}}); err != nil {
		return nil, fmt.Errorf("sealed: not a name and an algorithm of a purpose: %w", err)
	}
	k, ok := x.s.Keys[name]
	if !ok || !scopeForm.MatchString(k.Scope) {
		return nil, fmt.Errorf("sealed: the settings file: key %q needs an entry with a scope of 1 to 128 of A-Z, a-z, 0-9, '.', '_' and '-'", name)
	}
	for other, o := range x.s.Keys {
		if other != name && o.Scope == k.Scope {
			return nil, fmt.Errorf("sealed: the settings file: key %q: another key has its scope, and each key has a scope of its own", name)
		}
	}
	if len(octets) == 0 {
		return nil, errors.New("sealed: nothing to seal")
	}
	address := []string{addressForm, x.s.Installation, name, algorithm}
	req := &sealv1alpha1.SealRequest{Purpose: x.s.Service.Purpose, Scope: k.Scope, Address: address, Plaintext: octets}
	if n := proto.Size(req); n > x.s.Service.MaxRequestBytes {
		return nil, fmt.Errorf("sealed: the request is %d bytes, over service.maxRequestBytes (%d)", n, x.s.Service.MaxRequestBytes)
	}
	defer x.http.CloseIdleConnections()
	tctx, cancel := context.WithTimeout(ctx, tryTimeout)
	defer cancel()
	res, err := x.client.Seal(tctx, connect.NewRequest(req))
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("sealed: stopped: %w", ctx.Err())
		}
		code, reason, _ := outcome(err)
		return nil, fmt.Errorf("sealed: the key service did not seal key %q (%s)", name, failure(code, reason))
	}
	out, err := json.Marshal(sealedValue{
		Version: fileVersion, Algorithm: algorithm, Purpose: x.s.Service.Purpose, Scope: k.Scope, Address: address,
		Envelope: res.Msg.GetEnvelope(),
	})
	if err != nil {
		return nil, fmt.Errorf("sealed: %w", err)
	}
	return append(out, '\n'), nil
}
