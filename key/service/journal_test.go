package service_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/common/refusal"
	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
	"atoom.id/key/purpose"
	"atoom.id/key/service"
)

func TestARefusedCheckSaysWhichRightIsMissing(t *testing.T) {
	p := newPKI(t)
	for _, tc := range []struct {
		name, deny string
		ops        []purpose.Operation
		want       string
	}{
		{"seal", "seal", []purpose.Operation{purpose.Encrypt}, "seal"},
		{"open after a seal", "open", []purpose.Operation{purpose.Encrypt, purpose.Decrypt}, "open"},
		{"open alone", "open", []purpose.Operation{purpose.Decrypt}, "open"},
	} {
		f := newFake()
		f.setRights(func(op, _, _ string) error {
			if op == tc.deny {
				return refusal.New(connect.CodePermissionDenied, "rule", "")
			}
			return nil
		})
		s := serve(t, p, f)
		svc, _ := start(t, options(p, []purpose.Declaration{rootDecl("root", tc.ops...)}, s.addr))
		err := svc.Check(t.Context())
		want := `service: the root "root": ` + tc.want + ` with the seal purpose "pairs" and the scope "root", ` +
			`signed in with the token of the token file: the call failed: refused (permission_denied, rule)`
		if err == nil || err.Error() != want {
			t.Errorf("%s:\n got %v\nwant %s", tc.name, err, want)
		}
	}
}

func TestAProofThatIsRefusedSaysWhichRightIsMissing(t *testing.T) {
	p := newPKI(t)
	f := newFake()
	f.setRights(func(string, string, string) error { return refusal.New(connect.CodePermissionDenied, "rule", "") })
	s := serve(t, p, f)
	svc, _ := start(t, options(p, both, s.addr))
	_, err := svc.Proof(t.Context(), "root")
	if err == nil || !strings.Contains(err.Error(), `seal with the seal purpose "pairs" and the scope "root", signed in with the token`) {
		t.Errorf("%v", err)
	}
}

// The journal leaves out what is not known, and a call that ran out of time does not blame a store.
func TestTheLineOfAFailedCall(t *testing.T) {
	p := newPKI(t)
	for name, tc := range map[string]struct {
		setup  func(*fake)
		try    time.Duration
		code   connect.Code
		reason string
	}{
		"no answer in time": {func(f *fake) { f.setFault(slow(time.Second)) }, 100 * time.Millisecond, connect.CodeUnavailable, "slow"},
		"an unnamed answer": {func(f *fake) { f.setFault(answer(connect.CodePermissionDenied, "")) }, time.Minute, connect.CodePermissionDenied, "denied"},
	} {
		f := newFake()
		s := serve(t, p, f)
		tc.setup(f)
		log := &journal{}
		o := options(p, both, s.addr)
		o.TryTimeout, o.Logger = tc.try, log.logger()
		o.Caller = func(context.Context) string { return "" }
		_, c := start(t, o)
		_, err := encrypt(t.Context(), c, 1, "key")
		wantRefusal(t, name, err, tc.code, tc.reason)
		line := log.String()
		if !strings.Contains(line, "reason="+tc.reason) || strings.Contains(line, "caller=") || strings.Contains(line, "serviceReason=") {
			t.Errorf("%s: %s", name, line)
		}
	}
}

func TestTheLineOfAFailedCallNamesACallerThatIsKnown(t *testing.T) {
	p := newPKI(t)
	f := newFake()
	s := serve(t, p, f)
	f.setFault(answer(connect.CodePermissionDenied, "rule"))
	log := &journal{}
	o := options(p, both, s.addr)
	o.Logger, o.Caller = log.logger(), func(context.Context) string { return "the minter" }
	_, c := start(t, o)
	_, err := encrypt(t.Context(), c, 1, "key")
	wantRefusal(t, "denied", err, connect.CodePermissionDenied, "denied")
	if line := log.String(); !strings.Contains(line, `caller="the minter"`) || !strings.Contains(line, "serviceReason=rule") {
		t.Error(line)
	}
}

// A caller whose own deadline ran out is told so, not that a store failed.
func TestTheDeadlineOfACallerIsSlow(t *testing.T) {
	p := newPKI(t)
	f := newFake()
	s := serve(t, p, f)
	svc, err := service.New(options(p, both, s.addr))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	_, err = svc.Encrypt(ctx, connect.NewRequest(&keyv1alpha1.EncryptRequest{Purpose: "root", Context: ec(1), Plaintext: []byte("key")}))
	wantRefusal(t, "a deadline that passed", err, connect.CodeDeadlineExceeded, "slow")
}
