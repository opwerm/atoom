package telegram_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/durationpb"

	"atoom.id/ask"
	askv1alpha1 "atoom.id/ask/gen/atoom/ask/v1alpha1"
	"atoom.id/ask/telegram"
	"atoom.id/telegram/bot"
)

func german(cfg *ask.Config, o *telegram.Options) {
	tpl := cfg.Templates["kit-deploy"]
	tpl.Text["de"] = "Ausliefern {digest}?"
	o.Lines = map[string]telegram.Lines{"de": {
		Answered: "Beantwortet", Expired: "Abgelaufen", Cancelled: "Zurückgezogen", NotOpen: "Diese Taste ist nicht offen.",
		Taken: "Antwort angenommen.", TooLate: "Zu spät.", NotListed: "Du stehst nicht auf der Liste.",
	}}
}

func TestTheLinesOfTheLocaleOfTheQuestion(t *testing.T) {
	r := newRig(t, nil, german)
	res := ask.Ask(context.Background(), r.c, &askv1alpha1.AskRequest{
		Destination: "kit-approve", Template: "kit-deploy", IdempotencyKey: "de", ExpiresIn: durationpb.New(time.Minute), Locale: "de",
		Fields: map[string]*askv1alpha1.Value{"digest": {Value: &askv1alpha1.Value_StringValue{StringValue: "0a1b"}}},
	})
	if res.Outcome != ask.Opened || res.Locale != "de" {
		t.Fatal(res)
	}
	m := r.k.message(ref(r.fake.Messages()[0]))
	data := res.QuestionID + ":0"
	text := func(from int64) string {
		got, ok := r.answered(r.fake.Press(from, m, data), 5*time.Second)
		if !ok {
			t.Fatal("unanswered")
		}
		return got
	}
	want(t, text(300), "Du stehst nicht auf der Liste.")
	want(t, text(100), "Antwort angenommen.")
	want(t, text(100), "Zu spät.")
	ended := func(n int) string {
		deadline := time.Now().Add(5 * time.Second)
		for r.fake.Messages()[n].Edits == 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		return r.fake.Messages()[n].Text
	}
	want(t, ended(0), "Ausliefern 0a1b?\n\n— Beantwortet")
	// A locale with no lines of its own has the English ones, and so has a press of no known question with no default lines.
	id, om, odata := r.opened()
	if _, err := r.c.Cancel(context.Background(), connect.NewRequest(&askv1alpha1.CancelRequest{QuestionId: id})); err != nil {
		t.Fatal(err)
	}
	want(t, ended(1), "Deploy 0a1b?\n\n— Cancelled")
	want(t, r.press(100, om, odata), ask.TooLate)
	want(t, r.press(100, om, "gone:0"), ask.Unrecognized)
}

func TestTheDefaultLocaleSpeaksForAPressOfNoKnownQuestion(t *testing.T) {
	r := newRig(t, nil, func(_ *ask.Config, o *telegram.Options) {
		o.Lines = map[string]telegram.Lines{"en": {NotOpen: "Nothing to press here."}}
	})
	_, m, _ := r.opened()
	got, ok := r.answered(r.fake.Press(100, m, "gone:0"), 5*time.Second)
	if !ok || got != "Nothing to press here." {
		t.Error(got, ok)
	}
}

func TestLinesThatMayNotBeShownStopTheStart(t *testing.T) {
	for name, lines := range map[string]map[string]telegram.Lines{
		"locale":      {"english!": {}},
		"twice":       {"de": {}, "DE": {}},
		"two lines":   {"en": {Expired: "a\nb"}},
		"link":        {"en": {NotOpen: "see https://example.com"}},
		"long ending": {"en": {Answered: strings.Repeat("a", 91)}},
		"long answer": {"en": {Taken: strings.Repeat("a", 201)}},
		"blank":       {"en": {Held: " "}},
	} {
		if _, err := telegram.New(&bot.Client{}, telegram.Options{Lines: lines}); err == nil {
			t.Error(name, "accepted")
		} else if strings.Contains(err.Error(), "example.com") {
			t.Error(err)
		}
	}
	if _, err := telegram.New(&bot.Client{}, telegram.Options{Lines: map[string]telegram.Lines{"en": {Answered: strings.Repeat("a", 90)}}}); err != nil {
		t.Error(err)
	}
}
