package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"atoom.id/telegram/bot/bottest"
)

type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}
func (b *logBuffer) String() string { b.mu.Lock(); defer b.mu.Unlock(); return b.b.String() }

func TestTheStartLineNamesTheBotAndNotItsToken(t *testing.T) {
	log := &logBuffer{}
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(log, nil)))
	defer slog.SetDefault(before)
	// A short directory: the path of a UNIX socket is short.
	dir, err := os.MkdirTemp("", "tg")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	token, err := bottest.TokenFile(dir, bottest.Token)
	if err != nil {
		t.Fatal(err)
	}
	// Nothing listens there: the start line does not wait for the Bot API.
	config := filepath.Join(dir, "c.json")
	doc := `{"ask": {"templates": {"deploy": {"callers": ["uid:1000"], "answers": [{"name": "yes", "text": {"en": "Deploy"}}, {"name": "no", "text": {"en": "Do not"}}], "fields": {"digest": {"type": "string", "pattern": "[0-9a-f]+", "maxLength": 64}}, "text": {"en": "Deploy {digest}?"}}}, "destinations": {"release": {"to": ["-1000000000001"], "people": ["424242"], "callers": ["uid:1000"]}}}, "telegram": {"tokenFile": "TOKEN", "url": "http://127.0.0.1:1"}}`
	if err := os.WriteFile(config, []byte(strings.ReplaceAll(doc, "TOKEN", token)), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var stderr bytes.Buffer
	if code := run(ctx, []string{"serve", "--config", config, "--socket", filepath.Join(dir, "s"), "--allow-any-uid"}, &stderr, &stderr); code != 0 {
		t.Fatal(code, stderr.String())
	}
	if !strings.Contains(log.String(), "ask: starting\" bot_id=123456 ") {
		t.Error(log.String())
	}
	if strings.Contains(log.String(), bottest.Token) || strings.Contains(stderr.String(), bottest.Token) {
		t.Error("the token is in the output")
	}
}
