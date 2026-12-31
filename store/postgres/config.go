package postgres

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"atoom.id/common/secretfile"
	"atoom.id/common/tlsfiles"
)

// Settings say how the driver reaches PostgreSQL. The host gives a connection string, explicit values, or both (an explicit value wins
// over the string). Nothing here names an installation: the host decides every value (record 0021).
type Settings struct {
	// DSN is a libpq connection string, keyword/value or URL. Empty reads the libpq environment variables (PGHOST, PGSSLMODE, ...), with
	// pgx's defaults for what they leave out. Its sslmode, sslrootcert, sslcert and sslkey work as in libpq.
	DSN string
	// Host, Port, Database and User replace what the DSN says when they are set, before the TLS decisions: sslmode holds for Host, and
	// verify-full checks its name. With Host, prefer (the default) is TLS only. Host is one host; without Port it keeps the port of the
	// DSN's first host.
	Host     string
	Port     uint16
	Database string
	User     string
	// PasswordFile is a file that holds the password, read again at each new connection (a rotated password needs no restart). Empty
	// means the DSN's password, a passfile, or none (a client certificate).
	PasswordFile string
	// TLSCA, TLSCert and TLSKey are PEM files: the certificate authority of the server, and the client certificate and its key. With
	// TLSCA set the driver makes its own TLS configuration, which verifies the server's certificate and name (sslmode verify-full),
	// presents the client certificate when TLSCert and TLSKey are set, and reads the certificate and the key again at each new
	// connection, so that a rotated certificate is used without a restart. With TLSCA set the DSN's sslcert and sslkey are never used,
	// whether TLSCert is set or not. TLSCert and TLSKey without TLSCA are refused: a client certificate goes only to a server the
	// driver has verified.
	TLSCA   string
	TLSCert string
	TLSKey  string
	// TLSServerName is the name the server's certificate must hold; empty is the host. It works only together with TLSCA.
	TLSServerName string
	// MaxConns is the size of the connection pool; 0 is pgx's default.
	MaxConns int32
}

// PoolConfig is the pgx pool configuration of the settings. Every session sets synchronous_commit to on, whatever the server's default,
// so that a commit is acknowledged only once it is durable as the server is configured (record 0029).
func (s Settings) PoolConfig() (*pgxpool.Config, error) {
	cfg, err := s.parse() // Host, Port, Database and User are in it: nothing here or later replaces them
	if err != nil {
		return nil, err
	}
	cc := cfg.ConnConfig
	if s.MaxConns > 0 {
		cfg.MaxConns = s.MaxConns
	}
	if cc.RuntimeParams == nil {
		cc.RuntimeParams = map[string]string{}
	}
	cc.RuntimeParams["synchronous_commit"] = "on"
	if cc.RuntimeParams["application_name"] == "" {
		cc.RuntimeParams["application_name"] = "atoom-store-postgres"
	}
	if s.PasswordFile != "" {
		file := s.PasswordFile
		if _, err := readPassword(file); err != nil {
			return nil, err
		}
		cfg.BeforeConnect = func(_ context.Context, c *pgx.ConnConfig) error {
			pw, err := readPassword(file)
			if err != nil {
				return err
			}
			c.Password = pw
			return nil
		}
	}
	if err := s.applyTLS(cc); err != nil {
		return nil, err
	}
	return cfg, nil
}

func readPassword(file string) (string, error) {
	pw, err := secretfile.Secret(file)
	if err != nil {
		return "", fmt.Errorf("postgres: read the password file: %w", err)
	}
	return pw, nil
}

// applyTLS puts the driver's own TLS configuration on the connection and on every fallback, when the settings name a certificate
// authority. A fallback without TLS (sslmode prefer or allow) is dropped: with a CA named, the driver never speaks in the clear.
//
// The configuration replaces the one pgx made of the connection string. pgx keeps a client certificate that the connection string names by
// file with that configuration (sslcert, sslkey), so it is not used then: the certificate of TLSCert and TLSKey is in the configuration the
// driver builds (GetClientCertificate). The test tls_test.go holds it to the handshake.
func (s Settings) applyTLS(cc *pgx.ConnConfig) error {
	forHost, err := tlsfiles.Client("postgres", s.TLSCA, s.TLSCert, s.TLSKey, s.TLSServerName)
	if err != nil || forHost == nil {
		return err
	}
	cc.TLSConfig = forHost(cc.Host)
	kept := cc.Fallbacks[:0]
	for _, fb := range cc.Fallbacks {
		if fb.TLSConfig == nil {
			continue
		}
		fb.TLSConfig = forHost(fb.Host)
		kept = append(kept, fb)
	}
	cc.Fallbacks = kept
	return nil
}

// Open makes the pool of the settings. It connects lazily: the first call, or EnsureSchema, reaches the server.
func Open(ctx context.Context, s Settings) (*pgxpool.Pool, error) {
	cfg, err := s.PoolConfig()
	if err != nil {
		return nil, err
	}
	return pgxpool.NewWithConfig(ctx, cfg)
}
