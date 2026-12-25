package yubikeytest_test

import (
	"context"
	"crypto/x509"
	"testing"

	"atoom.id/key/pivattest/attesttest"
	"atoom.id/key/pivattest/pivtest"
	"atoom.id/key/yubikey/yubikeytest"
)

// The card's attestation certificate is shaped as a real card's unless the test says otherwise.
func TestTheAttestationCertificateOfTheCard(t *testing.T) {
	for name, tc := range map[string]struct {
		f9                     *attesttest.F9Options
		constraints, zeroStops bool
	}{
		"the default":         {nil, true, true},
		"no path length":      {&attesttest.F9Options{}, true, false},
		"no constraints":      {&attesttest.F9Options{NoBasicConstraints: true}, false, false},
		"a given path length": {&attesttest.F9Options{MaxPathLenZero: true}, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			sim := yubikeytest.New(t, yubikeytest.Options{F9: tc.f9})
			setup, err := sim.Service().CardSetup()
			if err != nil {
				t.Fatal(err)
			}
			made, err := setup.MakeKey(context.Background(), "root", pivtest.DefaultManagementKey)
			if err != nil {
				t.Fatal(err)
			}
			f9, err := x509.ParseCertificate(made.AttestationSigner)
			if err != nil {
				t.Fatal(err)
			}
			zero := f9.MaxPathLen == 0 && f9.MaxPathLenZero
			if f9.BasicConstraintsValid != tc.constraints || f9.IsCA != tc.constraints || zero != tc.zeroStops {
				t.Errorf("Basic Constraints %t, CA %t, path length %d (zero %t)", f9.BasicConstraintsValid, f9.IsCA, f9.MaxPathLen, f9.MaxPathLenZero)
			}
		})
	}
}
