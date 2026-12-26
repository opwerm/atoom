package conformance

import (
	"time"

	"atoom.id/notify"
	"atoom.id/sentence"
)

// Setup is what differs between two drivers under the kit.
type Setup struct {
	// Caller is the kit as the driver under test names it, such as "uid:1000".
	Caller string
	// To are the addresses of the named destinations.
	To []string
	// Domains is the rule of the class for a mail driver.
	Domains []string
	// Recipient is one the class takes, and Outside are ones it must refuse.
	Recipient string
	Outside   []string
}

// MailSetup is the setup of a driver whose addresses are mail addresses.
func MailSetup(caller string) Setup {
	return Setup{
		Caller: caller, To: []string{"ops@example.com"}, Domains: []string{"example.com"}, Recipient: "person@example.com",
		Outside: []string{
			"person@example.org", "person@sub.example.com", "Person <person@example.com>", "person@example.com, other@example.com",
			"person@example.com\r\nBcc: other@example.org", "person%example.org@example.com", "\"a@example.org\"@example.com", "person",
		},
	}
}

// other is a caller that is not the kit.
const other = "uid:4294967294"

// Config is the configuration a driver under the kit is started with.
func Config(s Setup) notify.Config {
	me := []string{s.Caller}
	lo, hi := int64(-5), int64(100)
	many := sentence.Rate{Count: 10_000, Per: sentence.Duration(time.Hour)}
	once := sentence.Rate{Count: 1, Per: sentence.Duration(time.Hour)}
	template := func(urgency string, callers []string, fields map[string]sentence.FieldSpec, text map[string]string) notify.Template {
		return notify.Template{Urgency: urgency, Callers: callers, Template: sentence.Template{Fields: fields, Text: text}}
	}
	counted := template(notify.UrgencyNormal, me, nil, nil)
	counted.Counted = true
	return notify.Config{
		Templates: map[string]notify.Template{
			"kit-normal": template(notify.UrgencyNormal, me, map[string]sentence.FieldSpec{
				"count": {Type: sentence.TypeNumber, Min: &lo, Max: &hi},
				"host":  {Type: sentence.TypeWord, Words: []string{"alpha", "beta"}},
				"at":    {Type: sentence.TypeTime},
				"addr":  {Type: sentence.TypeIP},
				"tag":   {Type: sentence.TypeString, Pattern: `[0-9a-z.+-]+`, MaxLength: 20},
			}, map[string]string{
				"en": "Kit notice\n{host} has {count} at {at} from {addr}, tag {tag}",
				"ru": "Проверка\n{host}: {count}, {at}, {addr}, {tag}",
			}),
			"kit-urgent": template(notify.UrgencyUrgent, me, nil, map[string]string{"en": "Kit urgent notice"}),
			"kit-free": template(notify.UrgencyNormal, me, map[string]sentence.FieldSpec{
				"free": {Type: sentence.TypeString, Pattern: `.*`, MaxLength: 128},
			}, map[string]string{"en": "Kit: {free} ."}),
			"kit-counted": counted,
			"kit-foreign": template(notify.UrgencyNormal, []string{other}, nil, map[string]string{"en": "Kit foreign"}),
		},
		Destinations: map[string]notify.Destination{
			"kit-ops":     {To: s.To, Callers: me},
			"kit-once":    {To: s.To, Callers: me, Rates: notify.Rates{Normal: once, Urgent: once}},
			"kit-foreign": {To: s.To, Callers: []string{other}},
		},
		Classes: map[string]notify.Class{
			"kit-person": {Callers: me, Templates: []string{"kit-urgent", "kit-free"}, Domains: s.Domains, Recipient: many},
		},
		Rates: notify.Rates{Normal: many, Urgent: many},
		Probe: notify.Probe{Recipients: many, Refusals: many},
	}
}
