package postgres_test

// The host, port, database and user of the settings count before pgx decides about TLS: the configuration is the one pgx builds for the
// same values written in the connection string. These tests need no PostgreSQL.

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"atoom.id/search/postgres"
)

// cleanEnvironment takes away what libpq's variables and the home directory would add.
func cleanEnvironment(t *testing.T) {
	t.Helper()
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); strings.HasPrefix(name, "PG") {
			t.Setenv(name, "") // put back at the end of the test
			if err := os.Unsetenv(name); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Setenv("HOME", t.TempDir())
}

func poolConfig(t *testing.T, s postgres.Settings) *pgxpool.Config {
	t.Helper()
	cfg, err := s.PoolConfig()
	if err != nil {
		t.Fatalf("%q: %v", s.DSN, err)
	}
	return cfg
}

func describeTLS(c *tls.Config) string {
	if c == nil {
		return "plain"
	}
	return fmt.Sprintf("tls(name=%q insecure=%t verify=%t roots=%t certs=%d)",
		c.ServerName, c.InsecureSkipVerify, c.VerifyPeerCertificate != nil, c.RootCAs != nil, len(c.Certificates))
}

func describeConfig(cfg *pgxpool.Config) string {
	c := cfg.ConnConfig
	out := fmt.Sprintf("%q:%d db=%q user=%q %s", c.Host, c.Port, c.Database, c.User, describeTLS(c.TLSConfig))
	for _, fb := range c.Fallbacks {
		out += fmt.Sprintf(" | %q:%d %s", fb.Host, fb.Port, describeTLS(fb.TLSConfig))
	}
	return out
}

func TestTheSettingsCountAsIfTheyStoodInTheConnectionString(t *testing.T) {
	p := newPKI(t)
	cleanEnvironment(t)
	const other = "host=other.example.invalid port=7000 dbname=x user=y"
	for _, host := range []string{"db.example.invalid", "192.0.2.7", "/run/pg"} {
		for _, mode := range []string{"disable", "allow", "prefer", "require", "verify-ca", "verify-full"} {
			for _, ca := range []string{"", p.caFile} {
				tail, query := "sslmode="+mode, "sslmode="+mode
				if ca != "" {
					tail, query = tail+" sslrootcert="+ca, query+"&sslrootcert="+ca
				}
				ref := poolConfig(t, postgres.Settings{DSN: "host=" + host + " port=6000 dbname=d user=u " + tail})
				asPGX := describeConfig(ref)
				// With the host from the settings, no attempt without TLS follows one with TLS.
				if ref.ConnConfig.TLSConfig != nil {
					ref.ConnConfig.Fallbacks = slices.DeleteFunc(ref.ConnConfig.Fallbacks, func(fb *pgconn.FallbackConfig) bool { return fb.TLSConfig == nil })
				}
				want := describeConfig(ref)
				noHost := postgres.Settings{DSN: "host=" + host + " port=7000 dbname=x user=y " + tail, Port: 6000, Database: "d", User: "u"}
				if got := describeConfig(poolConfig(t, noHost)); got != asPGX {
					t.Errorf("no host setting, host %s, %s:\n got %s\nwant %s", host, tail, got, asPGX)
				}
				all := postgres.Settings{Host: host, Port: 6000, Database: "d", User: "u"}
				with := func(dsn string) postgres.Settings { s := all; s.DSN = dsn; return s }
				cases := map[string]postgres.Settings{
					"settings":                    with(tail),
					"settings, URL":               with("postgres://?" + query),
					"settings over string":        with(other + " " + tail),
					"settings over URL":           with("postgresql://y:pw@other.example.invalid:7000/x?" + query),
					"settings over socket string": with("host=/var/run/postgresql port=7000 " + tail),
					"settings over socket URL":    with("postgres://?host=%2Fvar%2Frun%2Fpostgresql&" + query),
					"host alone over string":      {Host: host, DSN: "host=other.example.invalid port=6000 dbname=d user=u " + tail},
				}
				for name, s := range cases {
					if got := describeConfig(poolConfig(t, s)); got != want {
						t.Errorf("%s, host %s, %s:\n got %s\nwant %s", name, host, tail, got, want)
					}
				}
				env := map[string]string{"PGHOST": "other.example.invalid", "PGPORT": "7000", "PGDATABASE": "x", "PGUSER": "y", "PGSSLMODE": mode, "PGSSLROOTCERT": ca}
				for name, value := range env {
					t.Setenv(name, value)
				}
				if got := describeConfig(poolConfig(t, with(""))); got != want {
					t.Errorf("settings over environment, host %s, %s:\n got %s\nwant %s", host, tail, got, want)
				}
				t.Setenv("PGHOST", host)
				t.Setenv("PGPORT", "6000")
				t.Setenv("PGDATABASE", "d")
				t.Setenv("PGUSER", "u")
				if got := describeConfig(poolConfig(t, postgres.Settings{})); got != asPGX {
					t.Errorf("environment, host %s, %s:\n got %s\nwant %s", host, tail, got, asPGX)
				}
				for name := range env {
					t.Setenv(name, "")
				}
			}
		}
	}
}

// startServer records how each connection starts: "plain" for a startup message in the clear, "ssl" for an SSLRequest. With a
// certificate it answers an SSLRequest with 'S' and records whether the client accepted the certificate; without one it answers 'N',
// and records whatever the client still sends on that connection.
func startServer(t *testing.T, cert *tls.Certificate) (uint16, func() []string) {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	seen := make(chan string, 16)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.SetDeadline(time.Now().Add(5 * time.Second))
			var head [8]byte
			// pgx sends a CancelRequest (80877102) for a connection that failed, at any later time: it is no new connection.
			if _, err := io.ReadFull(c, head[:]); err == nil && binary.BigEndian.Uint32(head[4:]) != 80877102 {
				switch {
				case binary.BigEndian.Uint32(head[4:]) != 80877103:
					seen <- "plain"
				case cert == nil:
					seen <- "ssl"
					_, _ = c.Write([]byte{'N'})
					if n, _ := c.Read(make([]byte, 1)); n > 0 {
						seen <- "more on the same connection"
					}
				default:
					_, _ = c.Write([]byte{'S'})
					what := "ssl accepted"
					if tls.Server(c, &tls.Config{Certificates: []tls.Certificate{*cert}, MinVersion: tls.VersionTLS12}).Handshake() != nil {
						what = "ssl refused"
					}
					seen <- what
				}
			}
			_ = c.Close()
		}
	}()
	return uint16(ln.Addr().(*net.TCPAddr).Port), func() []string { //nolint:gosec // a port
		idle := 100 * time.Millisecond
		if cert != nil {
			idle = 2 * time.Second // the server may see the end of a handshake after the client has returned
		}
		var got []string
		for {
			select {
			case s := <-seen:
				got = append(got, s)
			case <-time.After(idle):
				return got
			}
		}
	}
}

// tryOnce tries the connection and its fallbacks once; the server ends each, so it fails.
func tryOnce(t *testing.T, s postgres.Settings) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if c, err := pgconn.ConnectConfig(ctx, &poolConfig(t, s).ConnConfig.Config); err == nil {
		_ = c.Close(ctx)
	}
}

func TestTheSSLModeHoldsForTheHostOfTheSettings(t *testing.T) {
	cleanEnvironment(t)
	for mode, want := range map[string][]string{
		"disable": {"plain"}, "allow": {"plain", "ssl"}, "prefer": {"ssl"},
		"require": {"ssl"}, "verify-ca": {"ssl"}, "verify-full": {"ssl"},
	} {
		for name, dsn := range map[string]string{
			"no host":       "user=atoom dbname=atoom sslmode=" + mode,
			"socket":        "host=/var/run/postgresql user=atoom sslmode=" + mode,
			"another host":  "host=other.example.invalid user=atoom sslmode=" + mode,
			"URL, no host":  "postgres:///atoom?sslmode=" + mode,
			"mode from env": "",
		} {
			if dsn == "" {
				t.Setenv("PGSSLMODE", mode)
			}
			port, seen := startServer(t, nil)
			tryOnce(t, postgres.Settings{DSN: dsn, Host: "127.0.0.1", Port: port})
			if got := seen(); !slices.Equal(got, want) {
				t.Errorf("sslmode=%s, %s: the server saw %q, want %q", mode, name, got, want)
			}
			t.Setenv("PGSSLMODE", "")
		}
	}
}

// With prefer, the default, a server that answers the SSLRequest with 'N' gets nothing more: no startup message and no password.
func TestPreferWithAHostSettingIsTLSOnly(t *testing.T) {
	cleanEnvironment(t)
	for _, dsn := range []string{
		"user=u password=s3cret",
		"host=other.example.invalid user=u password=s3cret sslmode=prefer",
		"postgres://u:s3cret@127.0.0.1/d",
	} {
		port, seen := startServer(t, nil)
		tryOnce(t, postgres.Settings{DSN: dsn, Host: "127.0.0.1", Port: port})
		if got := seen(); !slices.Equal(got, []string{"ssl"}) {
			t.Errorf("%q: the server saw %q, want one SSLRequest and nothing else", dsn, got)
		}
	}
}

func TestVerifyFullChecksTheNameOfTheHostOfTheSettings(t *testing.T) {
	p := newPKI(t) // its server certificate names 127.0.0.1 and not localhost
	cleanEnvironment(t)
	for _, c := range []struct{ inString, inSettings, want string }{
		{"127.0.0.1", "localhost", "ssl refused"},
		{"localhost", "127.0.0.1", "ssl accepted"},
	} {
		port, seen := startServer(t, &p.server)
		s := postgres.Settings{
			DSN:  fmt.Sprintf("host=%s user=atoom sslmode=verify-full sslrootcert=%s", c.inString, p.caFile),
			Host: c.inSettings, Port: port,
		}
		if got := poolConfig(t, s).ConnConfig.TLSConfig; got == nil || got.ServerName != c.inSettings {
			t.Errorf("%s over %s: %s", c.inSettings, c.inString, describeTLS(got))
		}
		tryOnce(t, s)
		if got := seen(); !slices.Contains(got, c.want) || (c.want == "ssl refused" && slices.Contains(got, "ssl accepted")) {
			t.Errorf("%s over %s: the server saw %q, want %q", c.inSettings, c.inString, got, c.want)
		}
	}
}

// A value of the settings arrives as it is and adds no other setting.
func TestTheSettingsArriveAsTheyAre(t *testing.T) {
	cleanEnvironment(t)
	values := []string{
		"a b", " lead and trail ", "it's", `"q"`, `back\slash`, `trail\`, `\'`, "100%", "%41", "a&b=c", "a+b", "@/?#:[]", "ü€",
		"x' sslmode='disable", `x\' sslmode=disable`, "x sslmode=disable", "x&sslmode=disable", "x?sslmode=disable", "a\nb",
	}
	for _, dsn := range []string{"sslmode=require", "postgres://?sslmode=require", "postgres://u0:pw@old.example.invalid/db0?sslmode=require"} {
		params := poolConfig(t, postgres.Settings{DSN: dsn}).ConnConfig.RuntimeParams
		for _, v := range values {
			c := poolConfig(t, postgres.Settings{DSN: dsn, Host: v, Database: v, User: v}).ConnConfig
			if c.Host != v || c.Database != v || c.User != v {
				t.Errorf("%s, %q: host %q, database %q, user %q", dsn, v, c.Host, c.Database, c.User)
			}
			if c.TLSConfig == nil || c.TLSConfig.ServerName != v || len(c.Fallbacks) != 0 || !maps.Equal(c.RuntimeParams, params) {
				t.Errorf("%s, %q: another setting changed: %s %v", dsn, v, describeTLS(c.TLSConfig), c.RuntimeParams)
			}
		}
		c := poolConfig(t, postgres.Settings{DSN: dsn, Database: "a,b", User: "c,d"}).ConnConfig
		if c.Database != "a,b" || c.User != "c,d" {
			t.Errorf("%s: database %q, user %q", dsn, c.Database, c.User)
		}
	}
}

// However the connection string ends, the settings win and the rest of the string stays.
func TestEveryEndOfTheConnectionStringTakesTheSettings(t *testing.T) {
	cleanEnvironment(t)
	for dsn, password := range map[string]string{
		"": "", "   ": "", "password=p": "p", "password=": "", "password = \t ": "", "user=": "", "host=": "", "port=": "", "dbname=": "",
		`password=p\`: "p", `password=p\\`: `p\`, `password=p\\\`: `p\`, `password=p\ `: "p ", `password=\`: "", "password=a=": "a=",
		"password='p q'": "p q", "password=''": "", "password=p   ": "p",
		"postgres://": "", "postgres://old": "", "postgres://old?": "", "postgres://old/db?sslmode=require&": "",
		"postgres://u0:p%3Fq@old:1/db0": "p?q", "postgres://u0:p?q@old:1/db0": "p?q", "postgres://u0:p?q@old": "p?q",
		"postgresql://old1:1,old2:2/db0":                                     "",
		"postgres://[2001:db8::1]:7/db0?host=z&port=8&dbname=w&user=v":       "",
		"postgres://old/db0?password=s&database=w&sslmode=require&host=old2": "s",
		"postgres://u@old.example.invalid/db0?password=abc?":                 "abc?",
		"postgres://old/db0?password=s&application_name=why?":                "s",
	} {
		c := poolConfig(t, postgres.Settings{DSN: dsn, Host: "h.example.invalid", Port: 6000, Database: "d", User: "u"}).ConnConfig
		if c.Host != "h.example.invalid" || c.Port != 6000 || c.Database != "d" || c.User != "u" || c.Password != password {
			t.Errorf("%q: %q:%d database %q user %q password %q, want password %q", dsn, c.Host, c.Port, c.Database, c.User, c.Password, password)
		}
		for _, fb := range c.Fallbacks {
			if fb.Host != "h.example.invalid" || fb.Port != 6000 {
				t.Errorf("%q: a fallback to %q:%d", dsn, fb.Host, fb.Port)
			}
		}
	}
}

// A '?' that ends the last value of a URL belongs to the value.
func TestAQuestionMarkAtTheEndOfAValueStays(t *testing.T) {
	cleanEnvironment(t)
	c := poolConfig(t, postgres.Settings{DSN: "postgres://u@old.example.invalid/db0?password=abc?", User: "v"}).ConnConfig
	if c.User != "v" || c.Password != "abc?" {
		t.Errorf("user %q, password %q", c.User, c.Password)
	}
	c = poolConfig(t, postgres.Settings{DSN: "postgres://old.example.invalid/db0?application_name=why?", User: "v"}).ConnConfig
	if c.User != "v" || c.RuntimeParams["application_name"] != "why?" {
		t.Errorf("user %q, application_name %q", c.User, c.RuntimeParams["application_name"])
	}
}

// A TLS setting or file that cannot be used is said so, without the string's text or a path.
func TestATLSFileThatCannotBeUsedIsSaidSoWithoutItsPath(t *testing.T) {
	cleanEnvironment(t)
	missing := filepath.Join(t.TempDir(), "s3cret")
	for _, s := range []postgres.Settings{
		{DSN: "host=h.example.invalid sslmode=verify-full sslrootcert=" + missing},
		{DSN: "host=h.example.invalid sslmode=require sslcert=" + missing},
		{DSN: "sslmode=verify-full sslrootcert=" + missing, Host: "h.example.invalid"},
	} {
		_, err := s.PoolConfig()
		if err == nil || !strings.Contains(err.Error(), "TLS setting or file") || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%q: %v", s.DSN, err)
		}
	}
}

func TestSeveralHostsInTheConnectionString(t *testing.T) {
	cleanEnvironment(t)
	const kv = "host=a.example.invalid,b.example.invalid port=1001,1002 user=u dbname=d sslmode=require"
	const url = "postgres://u@a.example.invalid:1001,b.example.invalid:1002/d?sslmode=require"
	hosts := func(s postgres.Settings) string {
		c := poolConfig(t, s).ConnConfig
		out := fmt.Sprintf("%s:%d", c.Host, c.Port)
		for _, fb := range c.Fallbacks {
			out += fmt.Sprintf(" %s:%d", fb.Host, fb.Port)
		}
		return out
	}
	for _, dsn := range []string{kv, url} {
		for _, c := range []struct {
			s    postgres.Settings
			want string
		}{
			// A host alone takes the port of the string's first host.
			{postgres.Settings{Host: "h.example.invalid"}, "h.example.invalid:1001"},
			{postgres.Settings{Host: "h.example.invalid", Port: 9}, "h.example.invalid:9"},
			{postgres.Settings{Port: 9}, "a.example.invalid:9 b.example.invalid:9"},
			{postgres.Settings{Database: "e"}, "a.example.invalid:1001 b.example.invalid:1002"},
		} {
			c.s.DSN = dsn
			if got := hosts(c.s); got != c.want {
				t.Errorf("%s, %+v: %s, want %s", dsn, c.s, got, c.want)
			}
		}
	}
	t.Setenv("PGHOST", "a.example.invalid,b.example.invalid")
	t.Setenv("PGPORT", "1001,1002")
	if got := hosts(postgres.Settings{Host: "h.example.invalid"}); got != "h.example.invalid:1001" {
		t.Errorf("from the environment: %s", got)
	}
}

// The passfile is asked for the server that the driver reaches.
func TestThePassfileIsReadForTheHostOfTheSettings(t *testing.T) {
	cleanEnvironment(t)
	file := filepath.Join(t.TempDir(), "pgpass")
	if err := os.WriteFile(file, []byte("old.example.invalid:*:*:*:old\nh.example.invalid:*:*:*:new\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := postgres.Settings{DSN: "host=old.example.invalid user=u passfile=" + file, Host: "h.example.invalid"}
	if got := poolConfig(t, s).ConnConfig.Password; got != "new" {
		t.Fatalf("the password %q, want the one of the settings' host", got)
	}
}

func TestSettingsThatTheStringCannotTakeAreRefused(t *testing.T) {
	cleanEnvironment(t)
	for name, s := range map[string]postgres.Settings{
		"two hosts":           {DSN: "password=s3cret", Host: "a.example.invalid,b.example.invalid"},
		"a NUL, keyword":      {DSN: "password=s3cret", User: "a\x00b"},
		"a NUL, URL":          {DSN: "postgres://u:s3cret@h", Database: "a\x00b"}, //nolint:gosec // a test password
		"a string that fails": {DSN: "password='s3cret", Host: "h"},
		"an open quote":       {DSN: "password='s3cret\\", Host: "h"},
	} {
		if _, err := s.PoolConfig(); err == nil || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
