package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"connectrpc.com/connect"

	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
	"atoom.id/blocks/seal/gen/atoom/seal/v1alpha1/sealv1alpha1connect"
	"atoom.id/key/purpose"
)

// The check of a root at the start: a value that is no secret, at an address that no context has.
const (
	checkForm  = "atoom.key.root.check.v1"
	checkValue = "atoom.key.root.check.v1"
)

func checkAddress(name string) []string { return []string{checkForm, name} }

// sealPurposes asks the service which purposes it seals and opens.
func (s *Service) sealPurposes(ctx context.Context) (map[string]bool, error) {
	sl := &slot{s: s}
	defer sl.free()
	res, err := ask(ctx, s, sl, -1, func(ctx context.Context, c sealv1alpha1connect.SealServiceClient) (*sealv1alpha1.CapabilitiesResponse, error) {
		res, err := c.Capabilities(ctx, connect.NewRequest(&sealv1alpha1.CapabilitiesRequest{}))
		if err != nil {
			return nil, err
		}
		return res.Msg, nil
	})
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, p := range res.GetPurposes() {
		if p.GetUse() == sealv1alpha1.Use_USE_SEAL {
			out[p.GetName()] = true
		}
	}
	return out, nil
}

// Check holds each declared root to the service, with the rights that the declaration asks for and no other. The service declares the
// seal purpose. A root that encrypts seals a value, and opens it again when it decrypts too. A root that only decrypts opens the proof
// of Options.Proofs; without one it asks to open what is not an envelope, which a service that lets it open answers "does not open".
//
// An error that wraps ErrUnavailable says that the service is away, locked or busy: try again. Any other is a setting or a right.
func (s *Service) Check(ctx context.Context) error {
	served, err := s.sealPurposes(ctx)
	if err != nil {
		return fmt.Errorf("service: the key service: %w", err)
	}
	for _, d := range s.purposes.List() {
		if !served[s.targets[d.Name].Purpose] {
			return fmt.Errorf("service: the root %q: the service does not declare its seal purpose", d.Name)
		}
		if err := s.checkRoot(ctx, d); err != nil {
			return fmt.Errorf("service: the root %q: %w", d.Name, err)
		}
	}
	return nil
}

func (s *Service) checkRoot(ctx context.Context, d purpose.Declaration) error {
	t, addr := s.targets[d.Name], checkAddress(d.Name)
	switch {
	case maySeal(d):
		envelope, err := s.seal(ctx, t, addr, []byte(checkValue))
		if err != nil || !d.Allows(purpose.Decrypt) {
			return err
		}
		return s.opensCheck(ctx, t, addr, envelope)
	case !d.Allows(purpose.Decrypt):
		return nil
	case s.proofs[d.Name] != "":
		proof, err := readProof(s.proofs[d.Name])
		if err != nil {
			return err
		}
		return s.opensCheck(ctx, t, addr, proof)
	}
	_, err := s.unseal(ctx, t, addr, make([]byte, 34))
	var ce *callError
	switch {
	case err == nil:
		return errAnswer
	case errors.As(err, &ce) && ce.kind == kindOpen:
		return nil
	}
	return err
}

// opensCheck opens a blob of the check and compares it. A blob that does not open here was made under another data key, scope or name.
func (s *Service) opensCheck(ctx context.Context, t Target, addr []string, envelope []byte) error {
	got, err := s.unseal(ctx, t, addr, envelope)
	switch {
	case err != nil:
		return err
	case !bytes.Equal(got, []byte(checkValue)):
		return errors.New("the proof opens to something else")
	}
	return nil
}

// Proof seals the check value under a root that may encrypt and returns the blob, for Options.Proofs of a process that may only
// decrypt. The blob is not secret.
func (s *Service) Proof(ctx context.Context, name string) ([]byte, error) {
	d, ok := s.purposes.Lookup(name)
	if !ok || !maySeal(d) {
		return nil, errors.New("service: a proof takes a declared root that encrypts")
	}
	envelope, err := s.seal(ctx, s.targets[name], checkAddress(name), []byte(checkValue))
	if err != nil {
		return nil, fmt.Errorf("service: the proof of %q: %w", name, err)
	}
	return envelope, nil
}

func readProof(path string) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // the path is the operator's own setting
	if err != nil {
		return nil, errors.New("the proof file cannot be read")
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxBlob+1))
	if err != nil || len(b) == 0 || len(b) > maxBlob {
		return nil, errors.New("the proof file is not a blob")
	}
	return b, nil
}
