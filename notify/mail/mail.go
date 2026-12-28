// Package mail is the mail driver of the notify port (record 0073): SMTP with TLS required, plain text, the subject from the first
// line of the template. No header of a message comes from the caller: the sender and the addresses are the configuration's (of a
// class, the one checked recipient), and the subject and the body are the rendered template.
//
// It dials the configured server itself: no proxy from the environment, and SMTP has no redirect. It logs nothing, and no error of it
// holds an address, a text, a password or a word of the server.
package mail

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime/quotedprintable"
	"net"
	"net/smtp"
	"net/textproto"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"atoom.id/common/secretfile"
	"atoom.id/notify"
	"atoom.id/sentence"
)

// The ways of TLS.
const (
	// TLSImplicit is TLS from the first byte (port 465).
	TLSImplicit = "tls"
	// TLSStart is STARTTLS before anything else (port 587). A server that does not offer it is not used.
	TLSStart = "starttls"
)

const (
	// TextLimit is the longest text of a notice, in characters.
	TextLimit = 4096
	// DefaultTimeout bounds one try, within the caller's deadline.
	DefaultTimeout = 30 * time.Second

	maxReplyBytes    = 1 << 20 // all a server may send on one connection
	maxPasswordBytes = 4 << 10
	maxCABytes       = 1 << 20
)

// Settings are the server and the sender. The password is in a file, never in the settings.
type Settings struct {
	Host string `json:"host"`
	// Port is 465 for "tls" and 587 for "starttls" when it is 0.
	Port int    `json:"port,omitempty"`
	TLS  string `json:"tls"` // "tls" or "starttls"
	// From is the sender: one plain address.
	From string `json:"from"`
	// Username and PasswordFile are set together, or neither. The file is read at each try, so that a new password needs no restart.
	Username     string `json:"username,omitempty"`
	PasswordFile string `json:"passwordFile,omitempty"`
	// CAFile is the PEM file of the authorities the server's certificate is checked against; "" is those of the system.
	CAFile string `json:"caFile,omitempty"`
	// Timeout is [DefaultTimeout] when it is 0.
	Timeout sentence.Duration `json:"timeout,omitempty"`
}

// Driver sends notices by mail. It is a [notify.Driver].
type Driver struct {
	s       Settings
	address string
	domain  string // of From, for the message ids
	roots   *x509.CertPool
}

var _ notify.Driver = (*Driver)(nil)

// New checks the settings, the password file and the CA file.
func New(s Settings) (*Driver, error) {
	switch s.TLS {
	case TLSImplicit:
		if s.Port == 0 {
			s.Port = 465
		}
	case TLSStart:
		if s.Port == 0 {
			s.Port = 587
		}
	default:
		return nil, errors.New(`mail: tls is "tls" or "starttls": there is no mail without TLS`)
	}
	if s.Host == "" || len(s.Host) > 253 || strings.ContainsAny(s.Host, " \r\n/@") || s.Port < 1 || s.Port > 65535 {
		return nil, errors.New("mail: host and port name a server")
	}
	from, domain, ok := notify.MailAddress(s.From)
	if !ok {
		return nil, errors.New("mail: from is one plain mail address")
	}
	s.From = from
	if (s.Username == "") != (s.PasswordFile == "") {
		return nil, errors.New("mail: username and passwordFile are set together")
	}
	if s.Timeout == 0 {
		s.Timeout = sentence.Duration(DefaultTimeout)
	}
	d := &Driver{s: s, address: net.JoinHostPort(s.Host, strconv.Itoa(s.Port)), domain: domain}
	if s.PasswordFile != "" {
		if _, err := readPassword(s.PasswordFile); err != nil {
			return nil, err
		}
	}
	if s.CAFile != "" {
		pem, err := readFile(s.CAFile, maxCABytes)
		if err != nil {
			return nil, fmt.Errorf("mail: caFile: %w", err)
		}
		d.roots = x509.NewCertPool()
		if !d.roots.AppendCertsFromPEM(pem) {
			return nil, errors.New("mail: caFile holds no certificate")
		}
	}
	return d, nil
}

func readFile(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // a configured file
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err == nil && int64(len(b)) > limit {
		err = errors.New("the file is too large")
	}
	return b, err
}

func readPassword(path string) (string, error) {
	b, err := secretfile.Read(path, maxPasswordBytes)
	if err != nil && !errors.Is(err, secretfile.ErrEmpty) {
		return "", fmt.Errorf("mail: passwordFile: %w", err)
	}
	p := strings.TrimRight(string(b), "\r\n")
	if p == "" || strings.ContainsAny(p, "\x00\r\n") {
		return "", errors.New("mail: passwordFile holds no password of one line")
	}
	return p, nil
}

// TextLimit implements [notify.Driver].
func (*Driver) TextLimit() int { return TextLimit }

// CheckDestination takes plain mail addresses.
func (*Driver) CheckDestination(to []string) error {
	for _, a := range to {
		if _, _, ok := notify.MailAddress(a); !ok {
			return errors.New("mail: an address is not one plain mail address")
		}
	}
	return nil
}

// CheckClass takes a class with at least one allowed domain.
func (*Driver) CheckClass(c notify.Class) error {
	if len(c.Domains) == 0 || slices.ContainsFunc(c.Domains, func(d string) bool { return !notify.MailDomain(d) }) {
		return errors.New("mail: a class names at least one domain")
	}
	return nil
}

// Recipient is one plain address in a domain of the class, exactly: a subdomain is another domain.
func (*Driver) Recipient(c notify.Class, recipient string) (string, bool) {
	a, domain, ok := notify.MailAddress(recipient)
	return a, ok && slices.ContainsFunc(c.Domains, func(d string) bool { return strings.EqualFold(d, domain) })
}

// Mailbox implements [notify.Mailboxes]: the local part without case and without what follows a "+", as most mail systems deliver
// "Person+tag" to the box of "person". Where a system keeps such addresses apart, they share one limit, which is the safe side.
func (*Driver) Mailbox(recipient string) string {
	local, domain, _ := strings.Cut(recipient, "@")
	local = strings.ToLower(local)
	if base, _, tagged := strings.Cut(local, "+"); tagged && base != "" {
		local = base
	}
	return local + "@" + strings.ToLower(domain)
}

var _ notify.Mailboxes = (*Driver)(nil)

// capped limits what is read from a server.
type capped struct {
	net.Conn
	left int
}

func (c *capped) Read(p []byte) (int, error) {
	if c.left <= 0 {
		return 0, errors.New("mail: the server sent too much")
	}
	n, err := c.Conn.Read(p[:min(len(p), c.left)])
	c.left -= n
	return n, err
}

// refusal is the refusal for an error of a step before the message was given over: the server's permanent reply is denied, and
// everything else (a temporary reply, the network, TLS) is engine. Nothing of the error is kept.
func refusal(err error) error {
	var reply *textproto.Error
	if errors.As(err, &reply) && reply.Code >= 500 {
		return notify.Refuse(notify.ReasonDenied, 0)
	}
	return notify.Refuse(notify.ReasonEngine, 0)
}

// Send makes one try. Up to the end of the message the server has taken nothing; once the message ends and no reply comes, the
// result is unknown.
func (d *Driver) Send(ctx context.Context, m notify.Message) (notify.Receipt, error) {
	var none notify.Receipt
	// The service checked the addresses; a driver linked by another host checks them again, as they go into commands and headers.
	if len(m.To) == 0 || d.CheckDestination(m.To) != nil || !utf8.ValidString(m.Text) {
		return none, notify.Refuse(notify.ReasonContent, 0)
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(d.s.Timeout))
	defer cancel()
	var password string
	if d.s.PasswordFile != "" {
		var err error
		if password, err = readPassword(d.s.PasswordFile); err != nil {
			return none, notify.Refuse(notify.ReasonEngine, 0)
		}
	}
	id, message := d.compose(m, time.Now())

	raw, err := (&net.Dialer{}).DialContext(ctx, "tcp", d.address)
	if err != nil {
		return none, notify.Refuse(notify.ReasonEngine, 0)
	}
	defer func() { _ = raw.Close() }()
	deadline, _ := ctx.Deadline()
	_ = raw.SetDeadline(deadline)
	// A cancelled call ends a read or a write that waits.
	stop := context.AfterFunc(ctx, func() { _ = raw.SetDeadline(time.Unix(1, 0)) })
	defer stop()

	var conn net.Conn = &capped{Conn: raw, left: maxReplyBytes}
	config := &tls.Config{ServerName: d.s.Host, RootCAs: d.roots, MinVersion: tls.VersionTLS12}
	if d.s.TLS == TLSImplicit {
		secured := tls.Client(conn, config)
		if err := secured.HandshakeContext(ctx); err != nil {
			return none, notify.Refuse(notify.ReasonEngine, 0)
		}
		conn = secured
	}
	c, err := smtp.NewClient(conn, d.s.Host)
	if err != nil {
		return none, refusal(err)
	}
	if d.s.TLS == TLSStart {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return none, notify.Refuse(notify.ReasonEngine, 0)
		}
		if err := c.StartTLS(config); err != nil {
			return none, refusal(err)
		}
	}
	// Whatever happened above, nothing is sent in clear.
	if _, ok := c.TLSConnectionState(); !ok {
		return none, notify.Refuse(notify.ReasonEngine, 0)
	}
	if d.s.Username != "" {
		if err := c.Auth(smtp.PlainAuth("", d.s.Username, password, d.s.Host)); err != nil {
			return none, refusal(err)
		}
	}
	if err := c.Mail(d.s.From); err != nil {
		return none, refusal(err)
	}
	// A refused address does not silence the others: the message goes to those the server takes. Only a reply of the server is a
	// refusal of one address; anything else ends the try.
	var taken []string
	temporary := false
	for _, to := range m.To {
		err := c.Rcpt(to)
		var reply *textproto.Error
		switch {
		case err == nil:
			taken = append(taken, to)
		case errors.As(err, &reply) && reply.Code != 421 && reply.Code >= 400:
			temporary = temporary || reply.Code < 500
		default:
			return none, refusal(err)
		}
	}
	if len(taken) == 0 {
		// All refused for good is denied; with a temporary reply among them the same message may pass later.
		if temporary {
			return none, notify.Refuse(notify.ReasonEngine, 0)
		}
		return none, notify.Refuse(notify.ReasonDenied, 0)
	}
	w, err := c.Data()
	if err != nil {
		return none, refusal(err)
	}
	if _, err := w.Write(message); err != nil {
		return none, notify.Refuse(notify.ReasonEngine, 0) // the end of the message never went out
	}
	// Close ends the message and reads the reply.
	if err := w.Close(); err != nil {
		var reply *textproto.Error
		switch {
		case !errors.As(err, &reply):
			return none, notify.ErrUnknown
		case reply.Code >= 400:
			return none, refusal(err)
		case reply.Code < 200 || reply.Code >= 300:
			return none, notify.ErrUnknown
		}
	}
	_ = c.Quit() // the message is taken; how the connection ends does not matter
	return notify.Receipt{Reference: id, Refused: len(m.To) - len(taken)}, nil
}

// compose makes the message and its id.
func (d *Driver) compose(m notify.Message, now time.Time) (id string, message []byte) {
	var random [16]byte
	_, _ = rand.Read(random[:]) // never fails (crypto/rand)
	id = "<" + hex.EncodeToString(random[:]) + "@" + d.domain + ">"
	subject, _, _ := strings.Cut(m.Text, "\n")
	var b bytes.Buffer
	b.WriteString("From: " + d.s.From + "\r\n")
	b.WriteString("To: " + strings.Join(m.To, ",\r\n ") + "\r\n")
	b.WriteString("Subject: " + encodeHeader(subject) + "\r\n")
	b.WriteString("Date: " + now.UTC().Format(time.RFC1123Z) + "\r\n")
	b.WriteString("Message-ID: " + id + "\r\n")
	b.WriteString("MIME-Version: 1.0\r\n")
	b.WriteString("Content-Type: text/plain; charset=utf-8\r\n")
	b.WriteString("Content-Transfer-Encoding: quoted-printable\r\n")
	b.WriteString("Auto-Submitted: auto-generated\r\n")
	b.WriteString("\r\n")
	q := quotedprintable.NewWriter(&b)
	_, _ = q.Write([]byte(m.Text)) // into a buffer: no error
	_ = q.Close()
	b.WriteString("\r\n")
	return id, b.Bytes()
}

// encodeHeader is s as the value of a header: as it is when it is short printable ASCII, else as encoded words (RFC 2047) folded on
// lines of their own, so that no byte of s can end a line.
func encodeHeader(s string) string {
	plain := len(s) <= 66 && !strings.Contains(s, "=?")
	for i := 0; plain && i < len(s); i++ {
		plain = s[i] >= ' ' && s[i] <= '~'
	}
	if plain {
		return s
	}
	var words []string
	for s != "" {
		n := min(len(s), 45)
		for n > 0 && n < len(s) && !utf8.RuneStart(s[n]) {
			n--
		}
		words = append(words, "=?utf-8?b?"+base64.StdEncoding.EncodeToString([]byte(s[:n]))+"?=")
		s = s[n:]
	}
	return strings.Join(words, "\r\n ")
}
