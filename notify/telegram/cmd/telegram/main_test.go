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
	doc := `{"notify": {"templates": {"backup-failed": {"urgency": "urgent", "callers": ["uid:1000"], "fields": {"count": {"type": "number", "min": 1, "max": 1000}}, "text": {"en": "Backup failed\n{count} jobs did not finish."}}}, "destinations": {"ops": {"to": ["-1000000000001"], "callers": ["uid:1000"]}}, "classes": {"person-telegram": {"callers": ["uid:1000"], "templates": ["backup-failed"]}}}, "telegram": {"tokenFile": "TOKEN", "url": "http://127.0.0.1:1"}}`
	if err := os.WriteFile(config, []byte(strings.ReplaceAll(doc, "TOKEN", token)), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var stderr bytes.Buffer
	if code := run(ctx, []string{"serve", "--config", config, "--socket", filepath.Join(dir, "s"), "--allow-any-uid"}, &stderr, &stderr); code != 0 {
		t.Fatal(code, stderr.String())
	}
	if !strings.Contains(log.String(), "notify: starting\" bot_id=123456 ") {
		t.Error(log.String())
	}
	if strings.Contains(log.String(), bottest.Token) || strings.Contains(stderr.String(), bottest.Token) {
		t.Error("the token is in the output")
	}
}
