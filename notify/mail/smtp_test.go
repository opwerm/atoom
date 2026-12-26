package mail_test

// A small SMTP server for the tests: enough of RFC 5321 for net/smtp, with TLS, AUTH PLAIN and the ways a server misbehaves.

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"mime/quotedprintable"
	"net"
	netmail "net/mail"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"atoom.id/notify/conformance"
)

// behaviour is what the server does.
type behaviour string

const (
	accept      behaviour = ""
	silent      behaviour = "silent"        // takes the message and closes
	stall       behaviour = "stall"         // takes the message and says nothing
	slowHello   behaviour = "slow-hello"    // no greeting
	noStartTLS  behaviour = "no-starttls"   // offers no STARTTLS
	denyRcpt    behaviour = "deny-rcpt"     // 550 for a recipient
	denyAuth    behaviour = "deny-auth"     // 535
	denyData    behaviour = "deny-data"     // 554 after the message
	later       behaviour = "later"         // 451 for the sender
	laterData   behaviour = "later-data"    // 421 after the message
	garbage     behaviour = "garbage"       // nonsense after the message
	flood       behaviour = "flood"         // a greeting without an end
	dropMidData behaviour = "drop-mid-data" // closes while the message arrives
)

type received struct {
	from string
	to   []string
	data string // as sent, the dot-stuffing undone, with CRLF
	auth string
	tls  bool
}

type server struct {
	t        *testing.T
	ln       net.Listener
	implicit bool
	config   *tls.Config
	caFile   string

	mu       sync.Mutex
	next     []behaviour // one for each connection to come
	always   behaviour
	messages []received
	sessions int
	conns    []net.Conn
}

// certificate makes a CA and a certificate of name it signed; it returns the server's TLS configuration and the CA's PEM file.
func certificate(t *testing.T, names []string, ips []net.IP) (*tls.Config, string) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(time.Hour), IsCA: true, KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(2), NotBefore: ca.NotBefore, NotAfter: ca.NotAfter, DNSNames: names, IPAddresses: ips,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	parsed, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificate(rand.Reader, leaf, parsed, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}, MinVersion: tls.VersionTLS12}, file
}

func newServer(t *testing.T, implicit bool) *server {
	t.Helper()
	return newServerWith(t, implicit, nil, []net.IP{net.ParseIP("127.0.0.1")})
}

// newServerWith is a server whose certificate has these names and addresses.
func newServerWith(t *testing.T, implicit bool, names []string, ips []net.IP) *server {
	t.Helper()
	config, ca := certificate(t, names, ips)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &server{t: t, ln: ln, implicit: implicit, config: config, caFile: ca}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			b := s.always
			if len(s.next) > 0 {
				b, s.next = s.next[0], s.next[1:]
			}
			s.sessions++
			s.conns = append(s.conns, c)
			s.mu.Unlock()
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { _ = c.Close() }()
				_ = c.SetDeadline(time.Now().Add(20 * time.Second))
				s.session(c, b)
			}()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		s.mu.Lock()
		for _, c := range s.conns {
			_ = c.Close()
		}
		s.mu.Unlock()
		wg.Wait()
	})
	return s
}

func (s *server) port() int { return s.ln.Addr().(*net.TCPAddr).Port }

func (s *server) got() []received {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.messages)
}

func (s *server) behave(b ...behaviour) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next = b
}

func (s *server) session(c net.Conn, b behaviour) {
	secured := false
	if s.implicit {
		tc := tls.Server(c, s.config)
		if tc.Handshake() != nil {
			return
		}
		c, secured = tc, true
	}
	r := bufio.NewReader(c)
	say := func(line string) { _, _ = io.WriteString(c, line+"\r\n") }
	switch b {
	case slowHello:
		_, _ = r.ReadString('\n')
		return
	case flood:
		for range 100_000 {
			if _, err := io.WriteString(c, "220-"+strings.Repeat("x", 100)+"\r\n"); err != nil {
				return
			}
		}
		return
	}
	say("220 test")
	m := received{}
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		verb, rest, _ := strings.Cut(line, " ")
		switch strings.ToUpper(verb) {
		case "EHLO", "HELO":
			say("250-test")
			if !secured && b != noStartTLS {
				say("250-STARTTLS")
			}
			say("250 AUTH PLAIN")
		case "STARTTLS":
			say("220 go")
			tc := tls.Server(c, s.config)
			if tc.Handshake() != nil {
				return
			}
			c, secured = tc, true
			r = bufio.NewReader(c)
		case "AUTH":
			if b == denyAuth {
				say("535 5.7.8 no, person@example.com")
				continue
			}
			_, blob, _ := strings.Cut(rest, " ")
			plain, _ := base64.StdEncoding.DecodeString(blob)
			m.auth = string(plain)
			say("235 ok")
		case "MAIL":
			if b == later {
				say("451 4.3.0 later")
				continue
			}
			m.from = between(rest)
			say("250 ok")
		case "RCPT":
			if b == denyRcpt {
				say("550 5.1.1 " + between(rest) + " unknown")
				continue
			}
			if strings.HasPrefix(between(rest), "gone@") {
				say("550 5.1.1 unknown")
				continue
			}
			if strings.HasPrefix(between(rest), "busy@") {
				say("450 4.2.1 busy")
				continue
			}
			m.to = append(m.to, between(rest))
			say("250 ok")
		case "DATA":
			say("354 go")
			var data strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if b == dropMidData {
					return
				}
				if l == ".\r\n" {
					break
				}
				data.WriteString(strings.TrimPrefix(l, "."))
			}
			m.data, m.tls = data.String(), secured
			switch b {
			case denyData:
				say("554 5.6.0 no")
				continue
			case laterData:
				say("421 4.7.0 later")
				return
			}
			s.mu.Lock()
			s.messages = append(s.messages, m)
			n := len(s.messages)
			s.mu.Unlock()
			switch b {
			case silent:
				return
			case stall:
				_, _ = r.ReadString('\n')
				return
			case garbage:
				say("what")
				return
			}
			say(fmt.Sprintf("250 2.0.0 queued %d", n))
		case "QUIT":
			say("221 bye")
			return
		case "*":
			say("501 aborted")
		default:
			say("502 no")
		}
	}
}

func between(s string) string {
	_, s, _ = strings.Cut(s, "<")
	s, _, _ = strings.Cut(s, ">")
	return s
}

// parse reads a received message as a mail program would.
func parse(t *testing.T, data string) (netmail.Header, string) {
	t.Helper()
	m, err := netmail.ReadMessage(strings.NewReader(data))
	if err != nil {
		t.Fatalf("the message cannot be read: %v", err)
	}
	body, err := io.ReadAll(quotedprintable.NewReader(m.Body))
	if err != nil {
		t.Fatalf("the body cannot be read: %v", err)
	}
	return m.Header, strings.TrimRight(strings.ReplaceAll(string(body), "\r\n", "\n"), "\n")
}

// sink is the server as the kit's sink.
type sink struct {
	t *testing.T
	s *server
}

func (k sink) Taken(context.Context) ([]conformance.Delivery, error) {
	var out []conformance.Delivery
	for _, m := range k.s.got() {
		_, body := parse(k.t, m.data)
		out = append(out, conformance.Delivery{To: m.to, Text: body})
	}
	return out, nil
}

func (k sink) Next(_ context.Context, b conformance.Behaviour) error {
	switch b {
	case conformance.Silent:
		k.s.behave(silent)
	case conformance.Denied:
		k.s.behave(denyRcpt)
	case conformance.Engine:
		k.s.behave(later)
	default:
		return conformance.ErrUnsupported
	}
	return nil
}
