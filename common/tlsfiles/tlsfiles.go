// Package tlsfiles makes the TLS configuration of a client from PEM files: the certificate authority of the server, and the client
// certificate and its key. It uses the standard library only.
//
// An error of a file that cannot be read names the file's path. No error holds the content of a file.
package tlsfiles

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
)

// Client returns the configuration to reach a host, or nil when no certificate authority is named, which leaves TLS to the caller.
//
// ca, cert and key are PEM files. The configuration verifies the server's certificate and name (serverName, or the host when it is empty)
// against ca alone, and presents the client certificate when cert and key are set. The certificate and the key are read again at each
// handshake, so that a rotated certificate is used without a restart; they are read once here too, so that a bad one is refused at start.
// cert and key without ca are refused: a client certificate goes only to a server that is verified.
//
// program begins every error text ("postgres"). The texts name the settings TLSCA, TLSCert and TLSKey and the flag --tls-ca, as its
// users call them.
func Client(program, ca, cert, key, serverName string) (func(host string) *tls.Config, error) {
	if ca == "" {
		if cert != "" || key != "" {
			return nil, errors.New(program + ": a client certificate needs the server's certificate authority (TLSCA, --tls-ca)")
		}
		return nil, nil
	}
	if (cert == "") != (key == "") {
		return nil, errors.New(program + ": a client certificate needs both the certificate and its key (TLSCert and TLSKey)")
	}
	pem, err := os.ReadFile(ca) //nolint:gosec // the host's own setting names the file
	if err != nil {
		return nil, fmt.Errorf("%s: read the certificate authority: %w", program, err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, errors.New(program + ": the certificate authority file holds no PEM certificate")
	}
	base := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}
	if cert != "" {
		load := func() (*tls.Certificate, error) {
			c, err := tls.LoadX509KeyPair(cert, key)
			if err != nil {
				return nil, fmt.Errorf("%s: the client certificate: %w", program, err)
			}
			return &c, nil
		}
		if _, err := load(); err != nil {
			return nil, err
		}
		base.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return load() }
	}
	return func(host string) *tls.Config {
		c := base.Clone()
		c.ServerName = serverName
		if c.ServerName == "" {
			c.ServerName = host
		}
		return c
	}, nil
}
