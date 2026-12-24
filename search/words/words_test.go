package words_test

import (
	"slices"
	"strings"
	"testing"

	"atoom.id/search"
	"atoom.id/search/words"
)

func open(t *testing.T, languages ...string) *words.Words {
	t.Helper()
	w, err := words.New(words.Options{Languages: languages})
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func written(ws []search.Word) string {
	var out []string
	for _, w := range ws {
		out = append(out, w.Written)
	}
	return strings.Join(out, " ")
}

func TestFoldingAndSplitting(t *testing.T) {
	w := open(t, "en", "nl", "ru")
	for text, want := range map[string]string{
		"Straße ΟΔΟΣ Łódź İzmir":       "strasse οδοσ lodz izmir",
		"Йод, йод; ёлка Ёлка":          "йод йод елка елка",
		"O'Neil's e-mail: a_b@x.org":   "o neil s e mail a b x org",
		"x² №7 ½ ﬁn":                   "x2 no7 1 2 fin",
		"e\u0301te\u0301 été":          "ete ete",
		"\x00nul\x01 --- !!!":          "nul",
		"":                             "",
		"日本語 テスト":                      "日本語 テスト",
		strings.Repeat("я", 300) + "!": strings.Repeat("я", 200),
	} {
		if got := written(w.Text(text, "")); got != want {
			t.Errorf("%q: %q, want %q", text, got, want)
		}
	}
}

func TestAWordSaysWhereItIsInTheTextAsSent(t *testing.T) {
	w := open(t, "en")
	text := "İİ Straße e\u0301te\u0301, ﬁn №7!"
	var got []string
	for _, x := range w.Text(text, "") {
		got = append(got, text[x.Start:x.End])
	}
	if want := []string{"İİ", "Straße", "e\u0301te\u0301", "ﬁn", "№7"}; !slices.Equal(got, want) {
		t.Errorf("%q, want %q", got, want)
	}
}

func TestFormsCarryTheirLanguage(t *testing.T) {
	w := open(t, "en", "nl", "ru")
	forms := func(ws []search.Word) []string { return ws[0].Forms }
	if got := forms(w.Text("huizen", "nl")); len(got) != 1 || !strings.HasPrefix(got[0], "nl:") {
		t.Errorf("a hint: %v", got)
	}
	if got := forms(w.Text("contracts", "")); !slices.Contains(got, "en:contract") {
		t.Errorf("no hint: %v", got)
	}
	if got := forms(w.Query("contracts", []string{"nl"})); slices.Contains(got, "en:contract") {
		t.Errorf("another language: %v", got)
	}
	if got := forms(w.Text("договоры", "")); len(got) != 1 || !strings.HasPrefix(got[0], "ru:") {
		t.Errorf("another alphabet: %v", got)
	}
	w.Forget()
	if got := forms(w.Text("contracts", "")); !slices.Contains(got, "en:contract") {
		t.Errorf("after Forget: %v", got)
	}
}

func TestNewRefuses(t *testing.T) {
	for name, o := range map[string]words.Options{
		"no language":         {},
		"an unknown language": {Languages: []string{"xx"}},
		"word lists":          {Languages: []string{"en"}, Digest: "00"},
	} {
		if _, err := words.New(o); err == nil {
			t.Error(name)
		}
	}
}
