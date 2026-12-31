package telegram_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"atoom.id/telegram"
)

func TestIDsBetweenTheTwoForms(t *testing.T) {
	for _, c := range []struct {
		kind telegram.Kind
		bare int64
		id   int64
	}{
		{telegram.User, 7, 7}, {telegram.Group, 7, -7}, {telegram.Channel, 7, -1000000000007},
		{telegram.User, 1 << 52, 1 << 52}, {telegram.Channel, 1<<52 - 1000000000000, -(1 << 52)},
	} {
		id, ok := telegram.ID(c.kind, c.bare)
		kind, bare, back := telegram.Peer(c.id)
		if !ok || !back || id != c.id || kind != c.kind || bare != c.bare {
			t.Errorf("%v %d: %d %v, back %v %d %v", c.kind, c.bare, id, ok, kind, bare, back)
		}
	}
	for _, id := range []int64{0, -1000000000000, 1<<52 + 1, -(1 << 52) - 1} {
		if _, _, ok := telegram.Peer(id); ok {
			t.Errorf("%d", id)
		}
	}
	if _, ok := telegram.ID(telegram.Group, 1000000000000); ok {
		t.Error("a group id that reads as a channel")
	}
	for _, s := range []string{"", "0", "-0", "007", "+7", " 7", "7 ", "@name", "7.0", "1e3", "99999999999999999999"} {
		if _, ok := telegram.ParseChatID(s); ok {
			t.Errorf("%q", s)
		}
	}
	if _, ok := telegram.ParseUserID("-7"); ok {
		t.Error("a group is not a person")
	}
}

func TestLengthAndSecrets(t *testing.T) {
	if got := telegram.UTF16Len("aж😀"); got != 4 {
		t.Error(got)
	}
	file := filepath.Join(t.TempDir(), "s")
	for content, want := range map[string]string{"x\n": "x", "x\r\n": "x", "": "", "\n": "", "a\nb": "", strings.Repeat("a", 64<<10+1): ""} {
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := telegram.ReadSecret(file)
		if got != want || (err == nil) != (want != "") {
			t.Errorf("%.10q: %q %v", content, got, err)
		}
		if err != nil && strings.Contains(err.Error(), "aaaa") {
			t.Error("the error holds the file")
		}
	}
	if _, err := telegram.ReadSecret("123:not-a-file-but-a-token"); err == nil || strings.Contains(err.Error(), "token") {
		t.Errorf("the error holds the path: %v", err)
	}
}
