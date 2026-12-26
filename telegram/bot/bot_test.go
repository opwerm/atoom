package bot_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"atoom.id/telegram/bot"
	"atoom.id/telegram/bot/bottest"
)

func client(t *testing.T, o bot.Options, token string) *bot.Client {
	t.Helper()
	file, err := bottest.TokenFile(t.TempDir(), token)
	if err != nil {
		t.Fatal(err)
	}
	o.TokenFile = file
	c, err := bot.New(o)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// check wants an *bot.Error of that kind, with no token, address or word of Telegram in it.
func check(t *testing.T, err error, kind bot.Kind) time.Duration {
	t.Helper()
	var e *bot.Error
	if !errors.As(err, &e) || e.Kind != kind {
		t.Fatalf("%v, want kind %d", err, kind)
	}
	for _, secret := range []string{"fake", "123456", "http", "424242", "Bad Request"} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("the error holds %q: %v", secret, err)
		}
	}
	return e.RetryAfter
}

func TestWhatAFailureMeans(t *testing.T) {
	s := bottest.New()
	defer s.Close()
	c := client(t, bot.Options{URL: s.URL, Dial: s.Dial}, bottest.Token)
	send := func() error {
		_, err := c.SendMessage(context.Background(), bot.Send{ChatID: 424242, Text: "x"})
		return err
	}
	for b, kind := range map[bottest.Behaviour]bot.Kind{
		bottest.Cut: bot.Unknown, bottest.Broken: bot.Unknown, bottest.Denied: bot.Denied, bottest.Unreachable: bot.NotSent,
	} {
		s.Next(b)
		check(t, send(), kind)
	}
	s.Next(bottest.Flood)
	if wait := check(t, send(), bot.Quota); wait != time.Minute {
		t.Error(wait)
	}
	// A wrong token.
	wrong := client(t, bot.Options{URL: s.URL}, "123456:"+strings.Repeat("x", 36))
	_, err := wrong.GetMe(context.Background())
	check(t, err, bot.Denied)
	_, err = wrong.GetUpdates(context.Background(), 0, 0)
	check(t, err, bot.Denied)
	s.Conflict(true)
	_, err = c.GetUpdates(context.Background(), 0, 0)
	check(t, err, bot.Conflict)
}

func TestAMessageIsPlainWithNoPreviewAndOnlyCallbacksAreAskedFor(t *testing.T) {
	s := bottest.New()
	defer s.Close()
	c := client(t, bot.Options{URL: s.URL}, bottest.Token)
	if _, err := c.SendMessage(context.Background(), bot.Send{ChatID: 1, Text: "see *this*", Silent: true}); err != nil {
		t.Fatal(err)
	}
	m := s.Messages()[0]
	if !m.Silent || !m.NoPreview || m.Text != "see *this*" {
		t.Error(m)
	}
	if _, err := c.GetUpdates(context.Background(), 0, 0); err != nil || !slices.Equal(s.Allowed(), []string{"callback_query"}) {
		t.Error(s.Allowed(), err)
	}
	if _, err := c.SendMessage(context.Background(), bot.Send{ChatID: 1, Text: strings.Repeat("😀", 2049)}); err == nil {
		t.Error("too long")
	}
}

func TestNoRedirectNoProxyNoLargeReply(t *testing.T) {
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy"} {
		t.Setenv(name, "http://192.0.2.1:1")
	}
	followed := false
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed = true }))
	defer other.Close()
	for name, h := range map[string]http.HandlerFunc{
		"redirect": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
		},
		"large": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"ok":true,"result":{"id":1},"x":"` + strings.Repeat("a", 5<<20) + `"}`))
		},
		"nonsense": func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("nonsense")) },
	} {
		srv := httptest.NewServer(h)
		_, err := client(t, bot.Options{URL: srv.URL}, bottest.Token).GetMe(context.Background())
		if err == nil {
			t.Errorf("%s: accepted", name)
		} else {
			check(t, err, bot.Unknown)
		}
		srv.Close()
	}
	if followed {
		t.Error("a redirect was followed")
	}
}

func TestACertificateThatIsNotProvenSendsNothing(t *testing.T) {
	reached := false
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	defer srv.Close()
	_, err := client(t, bot.Options{URL: srv.URL}, bottest.Token).GetMe(context.Background())
	check(t, err, bot.NotSent)
	if reached {
		t.Error("the token went to it")
	}
}

func TestOptionsThatAreRefused(t *testing.T) {
	file, err := bottest.TokenFile(t.TempDir(), bottest.Token)
	if err != nil {
		t.Fatal(err)
	}
	bad, _ := bottest.TokenFile(t.TempDir(), "not a token/../x")
	for _, o := range []bot.Options{
		{TokenFile: file, URL: "http://example.com"}, {TokenFile: file, URL: "ftp://127.0.0.1"}, {TokenFile: file, URL: "https://a@example.com"},
		{TokenFile: file, URL: "https://example.com?x=1"}, {TokenFile: bad}, {TokenFile: file + ".none"}, {TokenFile: file, CAFile: file},
	} {
		if _, err := bot.New(o); err == nil {
			t.Errorf("%+v", o)
		} else if strings.Contains(err.Error(), "not a token") {
			t.Error("the error holds the file")
		}
	}
}
