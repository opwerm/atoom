package conformance

import (
	"time"

	"atoom.id/ask"
	"atoom.id/sentence"
)

// Setup is what differs between two drivers under the kit.
type Setup struct {
	// Caller is the kit as the driver under test names it, such as "uid:1000".
	Caller string
	// To are the addresses of the destinations.
	To []string
	// People are two listed user ids, and Outsider one that is not listed.
	People   []string
	Outsider string
}

// PlainSetup is the setup of the test driver.
func PlainSetup(caller string) Setup {
	return Setup{Caller: caller, To: []string{"room"}, People: []string{"100", "200"}, Outsider: "300"}
}

// other is a caller that is not the kit.
const other = "uid:4294967294"

// openPerCaller is the limit of open questions of the kit's configuration.
const openPerCaller = 20

// Config is the configuration a driver under the kit is started with.
func Config(s Setup) ask.Config {
	me := []string{s.Caller}
	lo, hi := int64(0), int64(999)
	many := sentence.Rate{Count: 10_000, Per: sentence.Duration(time.Hour)}
	yesNo := []ask.Answer{
		{Name: "yes", Text: map[string]string{"en": "Yes", "ru": "Да"}},
		{Name: "no", Text: map[string]string{"en": "No", "ru": "Нет"}},
	}
	number := sentence.FieldSpec{Type: sentence.TypeNumber, Min: &lo, Max: &hi}
	template := func(callers []string, answers []ask.Answer, fields map[string]sentence.FieldSpec, text map[string]string) ask.Template {
		return ask.Template{Callers: callers, Answers: answers, Template: sentence.Template{Fields: fields, Text: text}}
	}
	return ask.Config{
		Templates: map[string]ask.Template{
			"kit-deploy": template(me, yesNo, map[string]sentence.FieldSpec{
				"digest": {Type: sentence.TypeString, Pattern: `[0-9a-f]+`, MaxLength: 64},
			}, map[string]string{"en": "Deploy {digest}?", "ru": "Выкатить {digest}?"}),
			"kit-free": template(me, yesNo, map[string]sentence.FieldSpec{
				"free": {Type: sentence.TypeString, Pattern: `.*`, MaxLength: 128},
			}, map[string]string{"en": "Kit: {free} ?"}),
			"kit-number": template(me, []ask.Answer{{Name: "first", Field: "a"}, {Name: "second", Field: "b"}, {Name: "third", Field: "c"}},
				map[string]sentence.FieldSpec{"a": number, "b": number, "c": number}, map[string]string{"en": "Which number is on the page?"}),
			"kit-signin": template(me, []ask.Answer{
				{Name: "first", Field: "a"}, {Name: "second", Field: "b"}, {Name: "third", Field: "c"},
				{Name: "not_me", Text: map[string]string{"en": "No, that was not me", "ru": "Нет, это не я"}},
			}, map[string]sentence.FieldSpec{"a": number, "b": number, "c": number},
				map[string]string{"en": "Which number is on the sign-in page?", "ru": "Какое число на странице входа?"}),
			"kit-foreign": template([]string{other}, yesNo, nil, map[string]string{"en": "Kit foreign?"}),
		},
		Destinations: map[string]ask.Destination{
			"kit-approve": {To: s.To, People: s.People, Callers: me},
			"kit-once":    {To: s.To, People: s.People, Callers: me, Rate: sentence.Rate{Count: 1, Per: sentence.Duration(time.Hour)}},
			"kit-foreign": {To: s.To, People: s.People, Callers: []string{other}},
		},
		Rate:          many,
		OpenPerCaller: openPerCaller,
	}
}
