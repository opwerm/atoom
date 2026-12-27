package conformance

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha512"
	"errors"
	"fmt"
	"io"

	"connectrpc.com/connect"

	"atoom.id/common/call"
	"atoom.id/common/refusal"
	pinreleasev1alpha1 "atoom.id/key/gen/atoom/key/pinrelease/v1alpha1"
	"atoom.id/key/gen/atoom/key/pinrelease/v1alpha1/pinreleasev1alpha1connect"
)

// The PIN release is a contract of its own (atoom.key.pinrelease.v1alpha1), so it is a part of the kit of its own. A driver that has
// it serves it apart from the key port, so its cases take a client of each. The kit reaches one driver and no second board: what a
// release does between two cards is for the driver's own tests.

// ReleaseClient is the PIN release service as a client sees it.
type ReleaseClient = pinreleasev1alpha1connect.PinReleaseServiceClient

// The reasons of the refusals of the PIN release that the kit meets.
const (
	reasonUnlocked    = "unlocked"
	reasonPINRefused  = "pin_refused"
	reasonRequestText = "request_text"
	reasonAnswerText  = "answer_text"
)

// ReleaseCase is one case of the PIN release.
type ReleaseCase struct {
	Name string
	Run  func(ctx context.Context, keys Client, release ReleaseClient) error
}

// ReleaseSuite returns the cases for a driver that serves the PIN release. The key port's client is of the same driver, which serves
// the purpose pin-release of Declaration. The cases hold whether the driver holds its PIN or not.
func ReleaseSuite() []ReleaseCase {
	return []ReleaseCase{
		{Name: "a request id that is not a UUIDv7 is refused", Run: caseReleaseBadID},
		{Name: "a text that is no request and no answer is refused", Run: caseReleaseBadTexts},
		{Name: "Begin answers a signed request, or says why not", Run: caseReleaseBegin},
	}
}

// NoReleaseSuite returns the case for a driver without a PIN: it does not mount the service. The release client is one for the
// socket of its key port.
func NoReleaseSuite() []ReleaseCase {
	return []ReleaseCase{{Name: "a driver without a PIN does not serve the PIN release", Run: caseNoRelease}}
}

// RunRelease runs the cases of one of the two suites and writes one line for each to out. A failed case fails the run, and so does a
// run with no case.
func RunRelease(ctx context.Context, keys Client, release ReleaseClient, cases []ReleaseCase, out io.Writer) error {
	var names []string
	for _, tc := range cases {
		if err := tc.Run(ctx, keys, release); err != nil {
			_, _ = fmt.Fprintf(out, "FAIL %s: %v\n", tc.Name, err)
			names = append(names, tc.Name)
			continue
		}
		_, _ = fmt.Fprintf(out, "ok   %s\n", tc.Name)
	}
	_, _ = fmt.Fprintf(out, "%d cases of the PIN release, %d ok, %d failed\n", len(cases), len(cases)-len(names), len(names))
	switch {
	case len(names) > 0:
		return fmt.Errorf("conformance: failed: %v", names)
	case len(cases) == 0:
		return errors.New("conformance: no case ran")
	}
	return nil
}

// DialRelease is Dial for the PIN release service.
func DialRelease(socket string) ReleaseClient {
	return pinreleasev1alpha1connect.NewPinReleaseServiceClient(httpClient(socket, false), "http://key", call.ClientOptions()...)
}

// DialReleaseHTTP1 is DialRelease for a driver that serves HTTP/1.1 only.
func DialReleaseHTTP1(socket string) ReleaseClient {
	return pinreleasev1alpha1connect.NewPinReleaseServiceClient(httpClient(socket, true), "http://key", call.ClientOptions()...)
}

func caseNoRelease(ctx context.Context, _ Client, r ReleaseClient) error {
	_, begin := r.Begin(ctx, connect.NewRequest(&pinreleasev1alpha1.BeginRequest{}))
	_, seal := r.Seal(ctx, connect.NewRequest(&pinreleasev1alpha1.SealRequest{}))
	_, finish := r.Finish(ctx, connect.NewRequest(&pinreleasev1alpha1.FinishRequest{}))
	for _, c := range []struct {
		name string
		err  error
	}{{"Begin", begin}, {"Seal", seal}, {"Finish", finish}} {
		if c.err == nil {
			return fmt.Errorf("%s: want unimplemented, got success", c.name)
		}
		if got := connect.CodeOf(c.err); got != connect.CodeUnimplemented {
			return fmt.Errorf("%s: want unimplemented, got %s", c.name, got)
		}
		if reason, ok := refusal.Reason(c.err); ok {
			return fmt.Errorf("%s: want no Refusal detail, got the reason %q", c.name, reason)
		}
	}
	return nil
}

func caseReleaseBadID(ctx context.Context, _ Client, r ReleaseClient) error {
	_, err := r.Begin(ctx, connect.NewRequest(&pinreleasev1alpha1.BeginRequest{RequestId: "not-a-uuid"}))
	return wantRefusal(err, connect.CodeInvalidArgument, reasonRequestText)
}

func caseReleaseBadTexts(ctx context.Context, _ Client, r ReleaseClient) error {
	_, err := r.Seal(ctx, connect.NewRequest(&pinreleasev1alpha1.SealRequest{RequestText: []byte("no request")}))
	if err := wantRefusal(err, connect.CodeInvalidArgument, reasonRequestText); err != nil {
		return fmt.Errorf("Seal: %w", err)
	}
	_, err = r.Finish(ctx, connect.NewRequest(&pinreleasev1alpha1.FinishRequest{AnswerText: []byte("no answer")}))
	if err := wantRefusal(err, connect.CodeInvalidArgument, reasonAnswerText); err != nil {
		return fmt.Errorf("Finish: %w", err)
	}
	return nil
}

// caseReleaseBegin: a driver that holds no PIN makes the request, with the id the caller leaves empty, and signs its text with the
// pin-release key; a driver that holds the PIN, or has a released PIN that its card refused, says so.
func caseReleaseBegin(ctx context.Context, keys Client, r ReleaseClient) error {
	ens, err := ensure(ctx, keys, PurposeRelease, ES384)
	if err != nil {
		return err
	}
	res, err := r.Begin(ctx, connect.NewRequest(&pinreleasev1alpha1.BeginRequest{}))
	if err != nil {
		if reason, _ := refusal.Reason(err); reason == reasonPINRefused {
			return wantRefusal(err, connect.CodeFailedPrecondition, reasonPINRefused)
		}
		return wantRefusal(err, connect.CodeFailedPrecondition, reasonUnlocked)
	}
	pub, err := parseECDSA(ens.GetSpkiDer(), "P-384")
	if err != nil {
		return err
	}
	m := res.Msg
	digest := sha512.Sum384(m.GetRequestText())
	if !ecdsa.VerifyASN1(pub, digest[:], m.GetRequestSignatureDer()) {
		return errors.New("the request is not signed with the pin-release key")
	}
	if len(m.GetEphemeralPublic()) != 97 || !bytes.Contains(m.GetRequestText(), m.GetEphemeralPublic()) {
		return errors.New("the request text does not carry the one-time public key of the answer")
	}
	return nil
}
