package mail_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"mime"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"atoom.id/notify"
	"atoom.id/notify/conformance"
	notifyv1alpha1 "atoom.id/notify/gen/atoom/notify/v1alpha1"
	"atoom.id/notify/mail"
	"atoom.id/sentence"
	"atoom.id/socket"
)

const (
	caller   = "uid:1000"
	password = "not-a-real-password"
)

func settings(t *testing.T, s *server, mode string) mail.Settings {
	t.Helper()
	file := filepath.Join(t.TempDir(), "password")
	if err := os.WriteFile(file, []byte(password+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return mail.Settings{
		Host: "127.0.0.1", Port: s.port(), TLS: mode, From: "notices@example.com", Username: "notices", PasswordFile: file, CAFile: s.caFile,
		Timeout: sentence.Duration(5 * time.Second),
	}
}

func driver(t *testing.T, s mail.Settings) *mail.Driver {
	t.Helper()
	d, err := mail.New(s)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

var message = notify.Message{To: []string{"ops@example.com"}, Text: "Kit subject\nsecond line"}

func reason(err error) string {
	var refused *notify.SendError
	switch {
	case err == nil:
		return "accepted"
	case errors.Is(err, notify.ErrUnknown):
		return "unknown"
	case errors.As(err, &refused):
		return refused.Reason
	}
	return "other: " + err.Error()
}

func TestSendBothWaysOfTLS(t *testing.T) {
	for _, mode := range []string{mail.TLSImplicit, mail.TLSStart} {
		t.Run(mode, func(t *testing.T) {
			s := newServer(t, mode == mail.TLSImplicit)
			d := driver(t, settings(t, s, mode))
			receipt, err := d.Send(context.Background(), notify.Message{
				To: []string{"ops@example.com", "second@example.com"}, Text: "Kit subject\n.a line that starts with a dot\n\nпроверка",
			})
			if err != nil {
				t.Fatal(err)
			}
			got := s.got()
			if len(got) != 1 {
				t.Fatalf("%d messages", len(got))
			}
			m := got[0]
			if !m.tls || m.from != "notices@example.com" || strings.Join(m.to, " ") != "ops@example.com second@example.com" ||
				m.auth != "\x00notices\x00"+password {
				t.Errorf("envelope: tls %v from %q to %v", m.tls, m.from, m.to)
			}
			h, body := parse(t, m.data)
			if h.Get("Subject") != "Kit subject" || body != "Kit subject\n.a line that starts with a dot\n\nпроверка" {
				t.Errorf("subject %q body %q", h.Get("Subject"), body)
			}
			if h.Get("Message-Id") != receipt.Reference || !strings.HasSuffix(receipt.Reference, "@example.com>") {
				t.Errorf("reference %q, header %q", receipt.Reference, h.Get("Message-Id"))
			}
			if h.Get("Content-Type") != "text/plain; charset=utf-8" || h.Get("From") != "notices@example.com" {
				t.Errorf("headers %v", h)
			}
		})
	}
}

// The headers of a message are exactly these, whatever the text holds.
var headers = []string{"Auto-Submitted", "Content-Transfer-Encoding", "Content-Type", "Date", "From", "Message-Id", "Mime-Version", "Subject", "To"}

func onlyOurHeaders(t *testing.T, data string) {
	t.Helper()
	h, _ := parse(t, data)
	for name := range h {
		found := false
		for _, want := range headers {
			found = found || name == want
		}
		if !found {
			t.Errorf("a header of somebody else: %s", name)
		}
	}
	for _, name := range headers {
		if len(h[name]) != 1 {
			t.Errorf("header %s: %d times", name, len(h[name]))
		}
	}
}

func TestAHostileTextAddsNoHeaderAndEndsNoMessage(t *testing.T) {
	s := newServer(t, true)
	d := driver(t, settings(t, s, mail.TLSImplicit))
	for _, text := range []string{
		"Subject\r\nBcc: other@example.org\r\n\r\nbody",
		"Subject\rBcc: other@example.org",
		"Ünïcode\r\nBcc: other@example.org",
		"body\n.\r\nMAIL FROM:<other@example.org>\r\n",
		"body\r\n.\r\nRCPT TO:<other@example.org>",
		"=?utf-8?q?x=0D=0ABcc:_other@example.org?=",
		strings.Repeat("long ", 300),
		strings.Repeat("ж", 2000),
	} {
		before := len(s.got())
		if _, err := d.Send(context.Background(), notify.Message{To: []string{"ops@example.com"}, Text: text}); err != nil {
			t.Fatalf("%q: %v", text[:7], err)
		}
		got := s.got()
		if len(got) != before+1 {
			t.Fatalf("%d messages for one send", len(got)-before)
		}
		m := got[before]
		if len(m.to) != 1 || m.from != "notices@example.com" {
			t.Errorf("envelope %q %v", m.from, m.to)
		}
		onlyOurHeaders(t, m.data)
		for _, line := range strings.Split(m.data, "\r\n") {
			if len(line) > 998 || strings.ContainsAny(line, "\r\n") {
				t.Errorf("a line of %d bytes, or with a bare CR or LF", len(line))
			}
		}
		h, _ := parse(t, m.data)
		subject, err := new(mime.WordDecoder).DecodeHeader(h.Get("Subject"))
		first, _, _ := strings.Cut(text, "\n")
		// An encoded word in a template is sent as its own letters, not decoded to what it says.
		if err != nil || strings.TrimSpace(subject) != strings.TrimSpace(first) && !strings.HasPrefix(first, "Subject\r") && !strings.HasSuffix(first, "\r") {
			t.Errorf("subject %q for %q: %v", subject, first, err)
		}
	}
}

func TestAHostileAddressNeverReachesTheServer(t *testing.T) {
	s := newServer(t, true)
	d := driver(t, settings(t, s, mail.TLSImplicit))
	for _, to := range []string{
		"a@example.com\r\nRCPT TO:<b@example.org>", "a@example.com>\r\nDATA", "a@example.com, b@example.org", "<a@example.com>",
		"a b@example.com", "a@example.com NOTIFY=NEVER", "",
	} {
		_, err := d.Send(context.Background(), notify.Message{To: []string{to}, Text: "x"})
		if reason(err) != notify.ReasonContent {
			t.Errorf("%q: %s", to, reason(err))
		}
	}
	if _, err := d.Send(context.Background(), notify.Message{Text: "x"}); reason(err) != notify.ReasonContent {
		t.Error("no address at all")
	}
	if s.sessions != 0 {
		t.Errorf("%d connections", s.sessions)
	}
}

func TestWhatAServerDoes(t *testing.T) {
	for _, c := range []struct {
		b     behaviour
		want  string
		taken int
	}{
		{silent, "unknown", 1},
		{stall, "unknown", 1},
		{garbage, "unknown", 1},
		{slowHello, notify.ReasonEngine, 0},
		{flood, notify.ReasonEngine, 0},
		{noStartTLS, notify.ReasonEngine, 0},
		{later, notify.ReasonEngine, 0},
		{laterData, notify.ReasonEngine, 0},
		{denyRcpt, notify.ReasonDenied, 0},
		{denyAuth, notify.ReasonDenied, 0},
		{denyData, notify.ReasonDenied, 0},
		{dropMidData, "", 0},
	} {
		t.Run(string(c.b), func(t *testing.T) {
			s := newServer(t, false)
			s.behave(c.b)
			set := settings(t, s, mail.TLSStart)
			set.Timeout = sentence.Duration(time.Second)
			start := time.Now()
			_, err := driver(t, set).Send(context.Background(), message)
			got := reason(err)
			// A connection that breaks while the message goes out: the end may or may not have left, so both answers are right,
			// and neither is accepted.
			if c.b == dropMidData {
				if got != "unknown" && got != notify.ReasonEngine {
					t.Errorf("%s", got)
				}
			} else if got != c.want {
				t.Errorf("%s, want %s", got, c.want)
			}
			if n := len(s.got()); n != c.taken {
				t.Errorf("%d messages taken, want %d", n, c.taken)
			}
			if time.Since(start) > 4*time.Second {
				t.Errorf("it took %v: the timeout is 1s", time.Since(start))
			}
			if err != nil && (strings.Contains(err.Error(), "example") || strings.Contains(err.Error(), password)) {
				t.Errorf("the error quotes an address or the password: %v", err)
			}
			if s.sessions != 1 {
				t.Errorf("%d connections for one try", s.sessions)
			}
		})
	}
}

func TestTheCallersDeadlineAndCancelEndTheTry(t *testing.T) {
	s := newServer(t, true)
	d := driver(t, settings(t, s, mail.TLSImplicit))
	s.behave(stall)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for len(s.got()) == 0 {
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
	}()
	start := time.Now()
	if _, err := d.Send(ctx, message); reason(err) != "unknown" {
		t.Errorf("cancelled after the message: %s", reason(err))
	}
	if time.Since(start) > 3*time.Second {
		t.Error("the cancel did not end the try")
	}
	ctx, cancel = context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	s.behave(slowHello)
	if _, err := d.Send(ctx, message); reason(err) != notify.ReasonEngine {
		t.Errorf("the deadline before the message: %s", reason(err))
	}
}

func TestACertificateThatIsNotTheServersIsRefused(t *testing.T) {
	for _, mode := range []string{mail.TLSImplicit, mail.TLSStart} {
		t.Run(mode, func(t *testing.T) {
			s := newServer(t, mode == mail.TLSImplicit)
			// Signed by another authority.
			set := settings(t, s, mode)
			_, set.CAFile = certificate(t, []string{"mail.example.com"}, nil)
			if _, err := driver(t, set).Send(context.Background(), message); reason(err) != notify.ReasonEngine {
				t.Errorf("another authority: %s", reason(err))
			}
			// The right authority, another name.
			s = newServerWith(t, mode == mail.TLSImplicit, []string{"mail.example.com"}, nil)
			if _, err := driver(t, settings(t, s, mode)).Send(context.Background(), message); reason(err) != notify.ReasonEngine {
				t.Errorf("another name: %s", reason(err))
			}
			// The system's authorities do not know the test's.
			set = settings(t, s, mode)
			set.CAFile = ""
			if _, err := driver(t, set).Send(context.Background(), message); reason(err) != notify.ReasonEngine {
				t.Errorf("the system's authorities: %s", reason(err))
			}
			if len(s.got()) != 0 {
				t.Error("a message went to a server that is not proven")
			}
		})
	}
}

func TestTheProxyOfTheEnvironmentIsNotUsed(t *testing.T) {
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "all_proxy", "https_proxy"} {
		t.Setenv(name, "socks5://192.0.2.1:1")
	}
	s := newServer(t, true)
	if _, err := driver(t, settings(t, s, mail.TLSImplicit)).Send(context.Background(), message); err != nil {
		t.Fatal(err)
	}
}

func TestSettingsThatAreRefusedAtStart(t *testing.T) {
	s := newServer(t, true)
	good := settings(t, s, mail.TLSImplicit)
	for name, change := range map[string]func(*mail.Settings){
		"no TLS":                           func(m *mail.Settings) { m.TLS = "" },
		"plain":                            func(m *mail.Settings) { m.TLS = "none" },
		"no host":                          func(m *mail.Settings) { m.Host = "" },
		"a host with a line":               func(m *mail.Settings) { m.Host = "a\r\nb" },
		"a port out of range":              func(m *mail.Settings) { m.Port = 70000 },
		"a sender with a name":             func(m *mail.Settings) { m.From = "Us <notices@example.com>" },
		"a user with no file":              func(m *mail.Settings) { m.PasswordFile = "" },
		"a file that is gone":              func(m *mail.Settings) { m.PasswordFile += ".none" },
		"a CA file that is no certificate": func(m *mail.Settings) { m.CAFile = m.PasswordFile },
	} {
		m := good
		change(&m)
		if _, err := mail.New(m); err == nil {
			t.Errorf("%s: accepted", name)
		} else if strings.Contains(err.Error(), password) {
			t.Errorf("%s: the error holds the password", name)
		}
	}
}

func TestAClassOfMail(t *testing.T) {
	d := &mail.Driver{}
	c := notify.Class{Domains: []string{"Example.com"}}
	if a, ok := d.Recipient(c, "Person+x@EXAMPLE.COM"); !ok || a != "Person+x@example.com" {
		t.Errorf("%q %v", a, ok)
	}
	for _, bad := range conformance.MailSetup("").Outside {
		if _, ok := d.Recipient(c, bad); ok {
			t.Errorf("%q is taken", bad)
		}
	}
	if d.CheckClass(notify.Class{}) == nil || d.CheckClass(notify.Class{Domains: []string{"*"}}) == nil {
		t.Error("a class without a domain")
	}
}

// The limit of one recipient, and of different recipients, counts a mailbox once however its address is written; the message goes
// to the address as it was given.
func TestOtherSpellingsOfAMailboxShareItsLimit(t *testing.T) {
	s := newServer(t, false)
	cfg := conformance.Config(conformance.MailSetup(caller))
	class := cfg.Classes["kit-person"]
	class.Recipient = sentence.Rate{Count: 2, Per: sentence.Duration(time.Hour)}
	cfg.Classes["kit-person"] = class
	cfg.Probe.Recipients = sentence.Rate{Count: 2, Per: sentence.Duration(time.Hour)}
	svc, err := notify.New(notify.Options{
		Config: cfg, Driver: driver(t, settings(t, s, mail.TLSStart)), Logger: slog.New(slog.DiscardHandler),
		Caller: func(context.Context) (string, bool) { return caller, true },
	})
	if err != nil {
		t.Fatal(err)
	}
	c, stop := conformance.InProcess(svc.Handler())
	defer stop()
	n := 0
	send := func(to string) string {
		n++
		res := notify.Send(context.Background(), c, &notifyv1alpha1.SendRequest{
			Destination: "kit-person", Template: "kit-urgent", Recipient: to, IdempotencyKey: "r" + strconv.Itoa(n),
		})
		if res.Outcome == notify.Accepted {
			return "accepted"
		}
		return res.Reason
	}
	for _, step := range [][2]string{
		{"Victim+one@example.com", "accepted"}, {"victim@example.com", "accepted"},
		{"victim+two@example.com", notify.ReasonQuota}, {"VICTIM@Example.com", notify.ReasonQuota},
		// Those were one recipient of the two different ones a caller may have.
		{"other@example.com", "accepted"}, {"third@example.com", notify.ReasonQuota},
	} {
		if got := send(step[0]); got != step[1] {
			t.Errorf("%s: %s, want %s", step[0], got, step[1])
		}
	}
	got := s.got()
	if len(got) != 3 || !strings.Contains(got[0].data, "To: Victim+one@example.com") {
		t.Errorf("%+v", got)
	}
}

func service(t *testing.T, s *server, log io.Writer) *notify.Service {
	t.Helper()
	svc, err := notify.New(notify.Options{
		Config: conformance.Config(conformance.MailSetup(caller)), Driver: driver(t, settings(t, s, mail.TLSStart)), Build: "mail",
		Caller: func(context.Context) (string, bool) { return caller, true },
		Logger: slog.New(slog.NewTextHandler(log, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

// Every field of a request is tried with a line break and a header of its own: the call is refused, or sends exactly one message with
// our headers and our recipient.
func TestHeaderInjectionByEveryFieldOfARequest(t *testing.T) {
	s := newServer(t, false)
	log := &bytes.Buffer{}
	c, stop := conformance.InProcess(service(t, s, log).Handler())
	defer stop()
	const bad = "\r\nBcc: other@example.org\r\n\r\n"
	str := func(v string) *notifyv1alpha1.Value {
		return &notifyv1alpha1.Value{Value: &notifyv1alpha1.Value_StringValue{StringValue: v}}
	}
	n := 0
	good := func() *notifyv1alpha1.SendRequest {
		n++
		return &notifyv1alpha1.SendRequest{
			Destination: "kit-ops", Template: "kit-normal", IdempotencyKey: "k" + strconv.Itoa(n),
			Fields: map[string]*notifyv1alpha1.Value{
				"count": {Value: &notifyv1alpha1.Value_Number{Number: 1}},
				"host":  {Value: &notifyv1alpha1.Value_Word{Word: "alpha"}},
				"at":    {Value: &notifyv1alpha1.Value_Time{Time: timestamppb.Now()}},
				"addr":  {Value: &notifyv1alpha1.Value_Ip{Ip: "192.0.2.1"}},
				"tag":   str("1.0"),
			},
		}
	}
	for name, change := range map[string]func(*notifyv1alpha1.SendRequest){
		"destination": func(m *notifyv1alpha1.SendRequest) { m.Destination += bad },
		"template":    func(m *notifyv1alpha1.SendRequest) { m.Template += bad },
		"recipient":   func(m *notifyv1alpha1.SendRequest) { m.Recipient = "a@example.com" + bad },
		"class recipient": func(m *notifyv1alpha1.SendRequest) {
			m.Destination, m.Template, m.Fields, m.Recipient = "kit-person", "kit-urgent", nil, "a@example.com"+bad
		},
		"key": func(m *notifyv1alpha1.SendRequest) { m.IdempotencyKey += bad },
		"host": func(m *notifyv1alpha1.SendRequest) {
			m.Fields["host"] = &notifyv1alpha1.Value{Value: &notifyv1alpha1.Value_Word{Word: "alpha" + bad}}
		},
		"addr": func(m *notifyv1alpha1.SendRequest) {
			m.Fields["addr"] = &notifyv1alpha1.Value{Value: &notifyv1alpha1.Value_Ip{Ip: "192.0.2.1" + bad}}
		},
		"tag":   func(m *notifyv1alpha1.SendRequest) { m.Fields["tag"] = str("1.0" + bad) },
		"extra": func(m *notifyv1alpha1.SendRequest) { m.Fields["a"+bad] = str("x") },
		"free": func(m *notifyv1alpha1.SendRequest) {
			m.Template, m.Fields = "kit-free", map[string]*notifyv1alpha1.Value{"free": str("x" + bad)}
		},
	} {
		req := good()
		change(req)
		if res := notify.Send(context.Background(), c, req); res.Outcome != notify.Refused {
			t.Errorf("%s: outcome %d", name, res.Outcome)
		}
	}
	if len(s.got()) != 0 {
		t.Fatalf("%d messages", len(s.got()))
	}
	// The locale is never a refusal: it selects a text of the configuration and goes nowhere else.
	req := good()
	req.Locale = "en" + bad
	if res := notify.Send(context.Background(), c, req); res.Outcome != notify.Accepted {
		t.Fatalf("locale: %d %q", res.Outcome, res.Reason)
	}
	got := s.got()
	if len(got) != 1 || strings.Join(got[0].to, " ") != "ops@example.com" || strings.Contains(got[0].data, "example.org") {
		t.Fatalf("locale: %v", got)
	}
	onlyOurHeaders(t, got[0].data)
	if strings.Contains(log.String(), "example.org") {
		t.Error("the log holds what a caller sent")
	}
}

// A message that went out with no reply is unknown, and the same key never sends it again. Nothing of the message is logged.
func TestUnknownIsNeverSentTwiceAndNothingIsLogged(t *testing.T) {
	s := newServer(t, false)
	log := &bytes.Buffer{}
	c, stop := conformance.InProcess(service(t, s, log).Handler())
	defer stop()
	s.behave(silent)
	req := &notifyv1alpha1.SendRequest{Destination: "kit-person", Recipient: "person@example.com", Template: "kit-urgent", IdempotencyKey: "once/2026"}
	for range 3 {
		if res := notify.Send(context.Background(), c, req); res.Outcome != notify.Unknown || res.Err != nil {
			t.Fatalf("outcome %d %v", res.Outcome, res.Err)
		}
	}
	if len(s.got()) != 1 || s.sessions != 1 {
		t.Fatalf("%d messages over %d connections", len(s.got()), s.sessions)
	}
	s.behave(denyRcpt)
	req.IdempotencyKey = "again"
	res := notify.Send(context.Background(), c, req)
	if res.Reason != notify.ReasonDenied || strings.Contains(res.Err.Error(), "person") {
		t.Fatalf("%d %q %v", res.Outcome, res.Reason, res.Err)
	}
	for _, secret := range []string{"person@", "Kit urgent", password, base64.StdEncoding.EncodeToString([]byte(password)), "5.1.1", "once/2026"} {
		if strings.Contains(log.String(), secret) {
			t.Errorf("the log holds %q:\n%s", secret, log)
		}
	}
	if !strings.Contains(log.String(), "outcome=unknown") || !strings.Contains(log.String(), "outcome=denied") {
		t.Errorf("the log:\n%s", log)
	}
}

func checkKit(t *testing.T, c conformance.Client, s *server) {
	t.Helper()
	results := conformance.Run(context.Background(), c, conformance.Options{Setup: conformance.MailSetup(caller), Sink: sink{t, s}})
	if len(results) != len(conformance.Cases()) {
		t.Fatalf("%d results", len(results))
	}
	for _, r := range results {
		t.Run(r.Name, func(t *testing.T) {
			if r.Err != nil {
				t.Error(r.Err)
			}
			// SMTP has no reply that says how long to wait.
			if r.Skipped != "" && r.Name != "a_quota_of_the_provider_says_how_long_to_wait" {
				t.Errorf("skipped: %s", r.Skipped)
			}
		})
	}
}

func TestKit(t *testing.T) {
	s := newServer(t, false)
	c, stop := conformance.InProcess(service(t, s, io.Discard).Handler())
	defer stop()
	checkKit(t, c, s)
}

func TestKitSocket(t *testing.T) {
	s := newServer(t, true)
	svc, err := notify.New(notify.Options{
		Config: conformance.Config(conformance.MailSetup("uid:" + strconv.Itoa(os.Getuid()))),
		Driver: driver(t, settings(t, s, mail.TLSImplicit)), Build: "mail", Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	// A UNIX socket path holds about 108 bytes: the temporary directory is a short one.
	dir, err := os.MkdirTemp("", "nm")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	path := filepath.Join(dir, "s")
	bound, err := socket.Listen(socket.Config{Socket: path})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	p, h := svc.Handler()
	go func() { done <- bound.Serve(ctx, p, h) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	results := conformance.Run(context.Background(), conformance.Dial(path), conformance.Options{
		Setup: conformance.MailSetup("uid:" + strconv.Itoa(os.Getuid())), Sink: sink{t, s},
	})
	for _, r := range results {
		if r.Err != nil {
			t.Errorf("%s: %v", r.Name, r.Err)
		}
	}
}

func TestARefusedAddressDoesNotSilenceTheOthers(t *testing.T) {
	s := newServer(t, true)
	d := driver(t, settings(t, s, mail.TLSImplicit))
	receipt, err := d.Send(context.Background(), notify.Message{To: []string{"gone@example.com", "ops@example.com", "busy@example.com"}, Text: "x"})
	if err != nil || receipt.Refused != 2 {
		t.Fatal(receipt, err)
	}
	if got := s.got(); len(got) != 1 || strings.Join(got[0].to, " ") != "ops@example.com" {
		t.Fatal(got)
	}
	for to, wanted := range map[string]string{"gone@example.com": notify.ReasonDenied, "busy@example.com": notify.ReasonEngine} {
		_, err := d.Send(context.Background(), notify.Message{To: []string{to}, Text: "x"})
		if reason(err) != wanted {
			t.Errorf("%s: %s", to, reason(err))
		}
	}
	if len(s.got()) != 1 {
		t.Error("a message with nobody to take it")
	}
}
