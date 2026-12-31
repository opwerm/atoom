package tlsfiles

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// selfSigned writes a TEST ONLY certificate and its key.
func selfSigned(t *testing.T) (certFile, keyFile string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test only"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kder, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certFile, keyFile = filepath.Join(dir, "a.crt"), filepath.Join(dir, "a.key")
	for file, block := range map[string]*pem.Block{certFile: {Type: "CERTIFICATE", Bytes: der}, keyFile: {Type: "PRIVATE KEY", Bytes: kder}} {
		if err := os.WriteFile(file, pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return certFile, keyFile
}

func TestNoCertificateAuthorityLeavesTLSToTheCaller(t *testing.T) {
	forHost, err := Client("p", "", "", "", "name")
	if forHost != nil || err != nil {
		t.Fatalf("%v, %v", forHost != nil, err)
	}
}

func TestTheConfigurationVerifiesTheHostAndPresentsTheCertificate(t *testing.T) {
	cert, key := selfSigned(t)
	for serverName, want := range map[string]string{"": "a.host", "other": "other"} {
		forHost, err := Client("p", cert, cert, key, serverName)
		if err != nil {
			t.Fatal(err)
		}
		c := forHost("a.host")
		if c.ServerName != want || c.InsecureSkipVerify || c.RootCAs == nil || c.GetClientCertificate == nil {
			t.Fatalf("%q: %+v", serverName, c)
		}
		if got, err := c.GetClientCertificate(nil); err != nil || len(got.Certificate) != 1 {
			t.Fatalf("the certificate: %v", err)
		}
	}
	forHost, err := Client("p", cert, "", "", "")
	if err != nil || forHost("h").GetClientCertificate != nil {
		t.Fatalf("an authority alone: %v", err)
	}
}

func TestSettingsThatCannotWorkAreRefused(t *testing.T) {
	cert, key := selfSigned(t)
	for name, c := range map[string]struct{ ca, cert, key, says string }{
		"a certificate with no authority": {"", cert, key, "needs the server's certificate authority"},
		"a certificate with no key":       {cert, cert, "", "needs both"},
		"a key with no certificate":       {cert, "", key, "needs both"},
		"an authority that is not there":  {cert + ".missing", "", "", "read the certificate authority"},
		"an authority that is not PEM":    {os.DevNull, "", "", "holds no PEM certificate"},
		"a key that does not match":       {cert, cert, cert, "the client certificate"},
	} {
		if _, err := Client("p", c.ca, c.cert, c.key, ""); err == nil || !strings.HasPrefix(err.Error(), "p: ") || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
