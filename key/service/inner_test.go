package service

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"connectrpc.com/connect"

	sealv1alpha1 "atoom.id/blocks/seal/gen/atoom/seal/v1alpha1"
	"atoom.id/blocks/seal/gen/atoom/seal/v1alpha1/sealv1alpha1connect"
	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
	"atoom.id/key/purpose"
)

func job(ctx context.Context, size int) *openJob {
	return &openJob{ctx: ctx, item: &sealv1alpha1.OpenItem{Envelope: make([]byte, size)}, done: make(chan openResult, 1)}
}

func TestWhatOneCallTakesFromTheQueue(t *testing.T) {
	ctx := t.Context()
	gone, cancel := context.WithCancel(ctx)
	cancel()
	for name, tc := range map[string]struct {
		jobs        []*openJob
		most        int
		taken, left int
	}{
		"up to the most":                  {[]*openJob{job(ctx, 1), job(ctx, 1), job(ctx, 1)}, 2, 2, 1},
		"up to 64 KiB":                    {[]*openJob{job(ctx, 30<<10), job(ctx, 30<<10), job(ctx, 30<<10)}, 64, 2, 1},
		"one that is larger goes alone":   {[]*openJob{job(ctx, 70<<10), job(ctx, 1)}, 64, 1, 1},
		"a job of a caller that has gone": {[]*openJob{job(gone, 1), job(ctx, 1), job(gone, 1)}, 64, 1, 0},
	} {
		s := &Service{pending: tc.jobs, maxBatch: tc.most}
		taken := s.take()
		if len(taken) != tc.taken || len(s.pending) != tc.left {
			t.Errorf("%s: %d taken, %d left", name, len(taken), len(s.pending))
		}
		for _, j := range taken {
			if j.ctx.Err() != nil {
				t.Errorf("%s: a job of a caller that has gone is sent", name)
			}
		}
	}
}

type correlation struct{}

func TestTheContextOfAGatheredCall(t *testing.T) {
	with := context.WithValue(t.Context(), correlation{}, "one caller's")
	near, far := time.Now().Add(time.Minute), time.Now().Add(time.Hour)
	first, cancelFirst := context.WithDeadline(with, far)
	second, cancelSecond := context.WithDeadline(with, near)
	defer cancelFirst()
	defer cancelSecond()

	ctx, stop := batchContext([]*openJob{job(first, 1)})
	if ctx.Value(correlation{}) == nil {
		t.Error("the call of one job does not carry the caller's values")
	}
	stop()

	for name, order := range map[string][]*openJob{"far, near": {job(first, 1), job(second, 1)}, "near, far": {job(second, 1), job(first, 1)}} {
		ctx, stop := batchContext(order)
		if d, ok := ctx.Deadline(); !ok || !d.Equal(far) {
			t.Errorf("%s: the deadline is %v, not the latest", name, d)
		}
		if ctx.Value(correlation{}) != nil {
			t.Errorf("%s: a gathered call carries one caller's values", name)
		}
		stop()
	}

	ctx, stop = batchContext([]*openJob{job(first, 1), job(with, 1)})
	if _, ok := ctx.Deadline(); ok {
		t.Error("a caller without a deadline, and the call has one")
	}
	stop()

	ctx, stop = batchContext([]*openJob{job(first, 1), job(second, 1)})
	defer stop()
	cancelFirst()
	select {
	case <-ctx.Done():
		t.Fatal("the call ended while a caller still waits")
	case <-time.After(50 * time.Millisecond):
	}
	cancelSecond()
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Error("every caller has gone, and the call goes on")
	}
}

func TestAPlaintextOfACallerThatWentIsWiped(t *testing.T) {
	s := &Service{}
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	key := func() []byte { return []byte("key material") }
	wiped := func(p []byte) bool { return bytes.Equal(p, make([]byte, len(p))) }

	// The caller's context ended before the answer was given.
	j, p := job(gone, 1), key()
	s.deliver(j, openResult{plaintext: p})
	if r := <-j.done; r.plaintext != nil || r.err == nil || !wiped(p) {
		t.Errorf("a context that ended: %q %v", p, r.err)
	}

	// The caller left before the answer was given.
	j, p = job(t.Context(), 1), key()
	s.abandon(j)
	s.deliver(j, openResult{plaintext: p})
	if !wiped(p) {
		t.Errorf("a caller that left first: %q", p)
	}

	// The answer was given, and the caller left without taking it.
	j, p = job(t.Context(), 1), key()
	s.deliver(j, openResult{plaintext: p})
	s.abandon(j)
	if !wiped(p) {
		t.Errorf("a caller that left after: %q", p)
	}
}

// spy stands in for the client of an address: it sees the very slices that the driver sends.
type spy struct {
	sealv1alpha1connect.SealServiceClient
	seal func(*sealv1alpha1.SealRequest) (*sealv1alpha1.SealResponse, error)
	open func(*sealv1alpha1.OpenRequest) (*sealv1alpha1.OpenResponse, error)
}

func (s spy) Seal(_ context.Context, r *connect.Request[sealv1alpha1.SealRequest]) (*connect.Response[sealv1alpha1.SealResponse], error) {
	res, err := s.seal(r.Msg)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(res), nil
}

func (s spy) Open(_ context.Context, r *connect.Request[sealv1alpha1.OpenRequest]) (*connect.Response[sealv1alpha1.OpenResponse], error) {
	res, err := s.open(r.Msg)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(res), nil
}

func spied(t *testing.T, c spy) *Service {
	t.Helper()
	s, err := New(Options{
		Addresses: []string{"http://127.0.0.1:1"}, SealPurpose: "pairs", Logger: slog.New(slog.DiscardHandler),
		Purposes: []purpose.Declaration{{Name: "root", Algorithm: purpose.ROOT, Operations: []purpose.Operation{purpose.Encrypt, purpose.Decrypt}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	s.backends[0].client = c
	return s
}

func TestKeyMaterialThatIsNotAnsweredIsWiped(t *testing.T) {
	context := &keyv1alpha1.EncryptionContext{Domain: "d", Installation: "i", Scope: "s", Purpose: "p", Generation: 1}
	var sent []byte
	refuse := func(r *sealv1alpha1.SealRequest) (*sealv1alpha1.SealResponse, error) {
		sent = r.Plaintext
		return nil, connect.NewWireError(connect.CodePermissionDenied, errors.New("no"))
	}
	take := func(r *sealv1alpha1.SealRequest) (*sealv1alpha1.SealResponse, error) {
		sent = r.Plaintext
		return &sealv1alpha1.SealResponse{Envelope: make([]byte, len(r.Plaintext)+envelopeOverhead)}, nil
	}
	wiped := func(name string) {
		if len(sent) == 0 || !bytes.Equal(sent, make([]byte, len(sent))) {
			t.Errorf("%s: %d octets were sent and are not wiped", name, len(sent))
		}
		sent = nil
	}

	// A data key whose seal failed.
	_, err := spied(t, spy{seal: refuse}).GenerateDataKey(t.Context(),
		connect.NewRequest(&keyv1alpha1.GenerateDataKeyRequest{Purpose: "root", Context: context, Spec: specAES256}))
	if err == nil {
		t.Fatal("the seal was refused, and the call succeeded")
	}
	wiped("a data key")

	// The DER of a private key, sealed or not.
	for name, answer := range map[string]func(*sealv1alpha1.SealRequest) (*sealv1alpha1.SealResponse, error){"a key pair sealed": take, "a key pair refused": refuse} {
		_, _ = spied(t, spy{seal: answer}).GenerateDataKeyPairWithoutPlaintext(t.Context(), connect.NewRequest(
			&keyv1alpha1.GenerateDataKeyPairWithoutPlaintextRequest{Purpose: "root", Context: context, Spec: specP256}))
		wiped(name)
	}
}

func TestTheTimeThatAServiceNamedDoesNotGoBack(t *testing.T) {
	b := &backend{}
	later := time.Now().Add(time.Minute)
	b.hold(later, time.Now())
	b.hold(later.Add(-30*time.Second), time.Now())
	if got := b.heldUntil(); !got.Equal(later) {
		t.Errorf("held until %v, not %v", got, later)
	}
}

func TestNoHalvesAfterTheTimeOfTheCall(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls := 0
	s := spied(t, spy{open: func(*sealv1alpha1.OpenRequest) (*sealv1alpha1.OpenResponse, error) {
		calls++
		cancel() // the time of the call ends while the answer is on its way
		return nil, connect.NewWireError(connect.CodePermissionDenied, errors.New("no"))
	}})
	batch := []*openJob{job(t.Context(), 1), job(t.Context(), 1)}
	sl := &slot{s: s}
	defer sl.free()
	s.openBatch(ctx, sl, -1, batch)
	if calls != 1 {
		t.Errorf("%d calls", calls)
	}
	for _, j := range batch {
		var ce *callError
		if r := <-j.done; !errors.As(r.err, &ce) || ce.kind != kindDenied {
			t.Errorf("the answer of a job: %v", r.err)
		}
	}
}

func TestARefusalThatArrivedIsARefusal(t *testing.T) {
	ctx := t.Context()
	late, cancel := context.WithTimeout(ctx, 0)
	defer cancel()
	<-late.Done()
	denied := connect.NewWireError(connect.CodePermissionDenied, errors.New("no"))
	for name, c := range map[string][2]context.Context{"the try's time is over": {ctx, late}, "the caller's too": {late, late}} {
		if got := classify(c[0], c[1], denied, &status{}); got.kind != kindDenied {
			t.Errorf("%s: %v", name, got)
		}
	}
	// What is no refusal is what the time says.
	other := connect.NewWireError(connect.CodeInternal, errors.New("no"))
	if got := classify(ctx, late, other, &status{}); got.kind != kindAway || got.cause != "timeout" {
		t.Errorf("a try that is over: %v", got)
	}
	if got := classify(late, late, other, &status{}); got.kind != kindCaller {
		t.Errorf("a caller that is over: %v", got)
	}
}

// A client certificate goes to an address with TLS only, and an error says no more than what is presented.
func TestTheSignInThatAnErrorNames(t *testing.T) {
	const (
		tls, unix, loopback = "keys.example:8443", "unix:/run/keys.sock", "http://127.0.0.1:8080"
		token, cert         = "signed in with the token of the token file", "signed in with the client certificate"
	)
	for name, tc := range map[string]struct {
		o    Options
		want string
	}{
		"a certificate over TLS":      {Options{Addresses: []string{tls}, CertFile: "c"}, cert},
		"a certificate on a socket":   {Options{Addresses: []string{unix}, CertFile: "c"}, "without a sign-in"},
		"a certificate on loopback":   {Options{Addresses: []string{loopback, unix}, CertFile: "c"}, "without a sign-in"},
		"a certificate on one of two": {Options{Addresses: []string{unix, tls}, CertFile: "c"}, cert + " (at an address with TLS only)"},
		"both on a socket":            {Options{Addresses: []string{unix}, CertFile: "c", TokenFile: "t"}, token},
		"both over TLS":               {Options{Addresses: []string{tls}, CertFile: "c", TokenFile: "t"}, token + " and the client certificate"},
		"nothing":                     {Options{Addresses: []string{tls}}, "without a sign-in"},
	} {
		if got := signInOf(tc.o); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}
