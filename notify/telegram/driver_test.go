package telegram_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"atoom.id/notify"
	"atoom.id/notify/conformance"
	notifyv1alpha1 "atoom.id/notify/gen/atoom/notify/v1alpha1"
	"atoom.id/notify/telegram"
	"atoom.id/socket"
	"atoom.id/telegram/bot"
	"atoom.id/telegram/bot/bottest"
)

const (
	caller    = "uid:1000"
	chat      = "-1000000000001"
	recipient = "424242"
)

func setup(who string) conformance.Setup {
	return conformance.Setup{Caller: who, To: []string{chat}, Recipient: recipient, Outside: []string{"0", "-5", "@somebody", "abc", "12.5", "007", " 7"}}
}

func driver(t *testing.T, fake *bottest.Server, token string) *telegram.Driver {
	t.Helper()
	file, err := bottest.TokenFile(t.TempDir(), token)
	if err != nil {
		t.Fatal(err)
	}
	client, err := bot.New(bot.Options{TokenFile: file, URL: fake.URL, Dial: fake.Dial})
	if err != nil {
		t.Fatal(err)
	}
	return telegram.New(client)
}

func service(t *testing.T, d *telegram.Driver, who string, log io.Writer) *notify.Service {
	t.Helper()
	s, err := notify.New(notify.Options{
		Config: conformance.Config(setup(who)), Driver: d, Build: "telegram",
		Caller: func(context.Context) (string, bool) { return who, true },
		Logger: slog.New(slog.NewTextHandler(log, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

type sink struct{ fake *bottest.Server }

func (k sink) Taken(context.Context) ([]conformance.Delivery, error) {
	var out []conformance.Delivery
	for _, m := range k.fake.Messages() {
		out = append(out, conformance.Delivery{To: []string{strconv.FormatInt(m.ChatID, 10)}, Text: m.Text})
	}
	return out, nil
}

func (k sink) Next(_ context.Context, b conformance.Behaviour) error {
	k.fake.Next(map[conformance.Behaviour]bottest.Behaviour{
		conformance.Silent: bottest.Cut, conformance.Denied: bottest.Denied, conformance.Engine: bottest.Unreachable, conformance.Quota: bottest.Flood,
	}[b])
	return nil
}

func kit(t *testing.T, c conformance.Client, fake *bottest.Server, who string) {
	t.Helper()
	results := conformance.Run(context.Background(), c, conformance.Options{Setup: setup(who), Sink: sink{fake}})
	if len(results) != len(conformance.Cases()) {
		t.Fatalf("%d results", len(results))
	}
	for _, r := range results {
		t.Run(r.Name, func(t *testing.T) {
			if r.Err != nil {
				t.Error(r.Err)
			}
			if r.Skipped != "" {
				t.Errorf("skipped: %s", r.Skipped)
			}
		})
	}
}

func TestKit(t *testing.T) {
	fake := bottest.New()
	defer fake.Close()
	c, stop := conformance.InProcess(service(t, driver(t, fake, bottest.Token), caller, io.Discard).Handler())
	defer stop()
	kit(t, c, fake, caller)
}

func TestKitSocket(t *testing.T) {
	fake := bottest.New()
	defer fake.Close()
	who := "uid:" + strconv.Itoa(os.Getuid())
	svc, err := notify.New(notify.Options{
		Config: conformance.Config(setup(who)), Driver: driver(t, fake, bottest.Token), Build: "telegram",
		Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("", "nt")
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
	kit(t, conformance.Dial(path), fake, who)
}

func TestSoundCutAndAWrongToken(t *testing.T) {
	fake := bottest.New()
	defer fake.Close()
	log := &bytes.Buffer{}
	c, stop := conformance.InProcess(service(t, driver(t, fake, bottest.Token), caller, log).Handler())
	defer stop()
	send := func(template, recipientOf, key string) notify.Result {
		destination := "kit-ops"
		if recipientOf != "" {
			destination = "kit-person"
		}
		return notify.Send(context.Background(), c, &notifyv1alpha1.SendRequest{Destination: destination, Recipient: recipientOf, Template: template, IdempotencyKey: key})
	}
	if res := send("kit-urgent", "", "a"); res.Outcome != notify.Accepted || res.Reference != "1" {
		t.Fatal(res)
	}
	if res := send("kit-urgent", recipient, "b"); res.Outcome != notify.Accepted {
		t.Fatal(res)
	}
	m := fake.Messages()
	if m[0].Silent || !m[0].NoPreview || len(m[0].Buttons) != 0 || m[1].ChatID != 424242 {
		t.Error(m)
	}
	// Sent and cut off: unknown, and never sent twice.
	fake.Next(bottest.Cut)
	for range 2 {
		if res := send("kit-urgent", "", "cut"); res.Outcome != notify.Unknown || res.Err != nil {
			t.Fatal(res)
		}
	}
	if len(fake.Messages()) != 3 {
		t.Fatal(len(fake.Messages()))
	}
	fake.Next(bottest.Denied)
	if res := send("kit-urgent", recipient, "d"); res.Reason != notify.ReasonDenied || strings.Contains(res.Err.Error(), recipient) {
		t.Error(res)
	}
	for _, secret := range []string{recipient, bottest.Token, "fakefake", "Kit urgent", "Bad Request", "1000000000001"} {
		if strings.Contains(log.String(), secret) {
			t.Errorf("the log holds %q", secret)
		}
	}
	wrong, stopWrong := conformance.InProcess(service(t, driver(t, fake, "123456:"+strings.Repeat("x", 36)), caller, io.Discard).Handler())
	defer stopWrong()
	c = wrong
	if res := send("kit-urgent", "", "w"); res.Reason != notify.ReasonDenied || res.Retry {
		t.Error(res)
	}
}

func TestASilentNoticeAndOneChatOnly(t *testing.T) {
	fake := bottest.New()
	defer fake.Close()
	d := driver(t, fake, bottest.Token)
	if _, err := d.Send(context.Background(), notify.Message{To: []string{chat}, Text: "x"}); err != nil || !fake.Messages()[0].Silent {
		t.Fatal(err, fake.Messages())
	}
	for _, to := range [][]string{nil, {chat, chat}, {"@name"}, {"0"}} {
		if d.CheckDestination(to) == nil {
			t.Error(to)
		}
	}
	if d.CheckClass(notify.Class{Domains: []string{"example.com"}}) == nil {
		t.Error("domains")
	}
}
