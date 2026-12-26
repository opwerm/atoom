package conformance

import (
	"context"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	"atoom.id/notify"
	notifyv1alpha1 "atoom.id/notify/gen/atoom/notify/v1alpha1"
)

type testCase struct {
	name string
	run  func(*run)
}

type fields = map[string]*notifyv1alpha1.Value

func number(n int64) *notifyv1alpha1.Value {
	return &notifyv1alpha1.Value{Value: &notifyv1alpha1.Value_Number{Number: n}}
}

func word(s string) *notifyv1alpha1.Value {
	return &notifyv1alpha1.Value{Value: &notifyv1alpha1.Value_Word{Word: s}}
}

func ip(s string) *notifyv1alpha1.Value {
	return &notifyv1alpha1.Value{Value: &notifyv1alpha1.Value_Ip{Ip: s}}
}

func str(s string) *notifyv1alpha1.Value {
	return &notifyv1alpha1.Value{Value: &notifyv1alpha1.Value_StringValue{StringValue: s}}
}

func at(t time.Time) *notifyv1alpha1.Value {
	return &notifyv1alpha1.Value{Value: &notifyv1alpha1.Value_Time{Time: timestamppb.New(t)}}
}

var when = time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)

// normal is a good request of kit-normal.
func (r *run) normal() *notifyv1alpha1.SendRequest {
	r.n++
	return &notifyv1alpha1.SendRequest{
		Destination: "kit-ops", Template: "kit-normal", IdempotencyKey: r.id + "/" + string(rune('a'+r.n%26)) + strings.Repeat("x", r.n/26),
		Fields: fields{"count": number(-3), "host": word("beta"), "at": at(when), "addr": ip("2001:db8::1"), "tag": str("0.1.0")},
	}
}

// free is a request of kit-free with the value of its one field.
func (r *run) free(v string) *notifyv1alpha1.SendRequest {
	req := r.normal()
	req.Template, req.Fields = "kit-free", fields{"free": str(v)}
	return req
}

func (r *run) urgent() *notifyv1alpha1.SendRequest {
	req := r.normal()
	req.Template, req.Fields = "kit-urgent", nil
	return req
}

func (r *run) toPerson(recipient string) *notifyv1alpha1.SendRequest {
	req := r.urgent()
	req.Destination, req.Recipient = "kit-person", recipient
	return req
}

func (r *run) send(req *notifyv1alpha1.SendRequest) notify.Result {
	ctx, cancel := r.callContext()
	defer cancel()
	return notify.Send(ctx, r.c, req)
}

func (r *run) taken() []Delivery {
	ctx, cancel := r.callContext()
	defer cancel()
	d, err := r.o.Sink.Taken(ctx)
	if err != nil {
		r.fatalf("the sink: %w", err)
	}
	return d
}

func (r *run) next(b Behaviour) {
	ctx, cancel := r.callContext()
	defer cancel()
	if err := r.o.Sink.Next(ctx, b); err != nil {
		if err == ErrUnsupported { //nolint:errorlint // returned as it is
			r.skipped = "the sink cannot make its provider " + string(b)
			panic(errStop)
		}
		r.fatalf("the sink: %w", err)
	}
}

// accepted sends and wants one delivery, which it returns.
func (r *run) accepted(req *notifyv1alpha1.SendRequest) (Delivery, notify.Result) {
	before := len(r.taken())
	res := r.send(req)
	if res.Outcome != notify.Accepted {
		r.fatalf("want accepted, got outcome %d, reason %q, %v", res.Outcome, res.Reason, res.Err)
	}
	after := r.taken()
	if len(after) != before+1 {
		r.fatalf("want one delivery, got %d", len(after)-before)
	}
	return after[before], res
}

// refused sends and wants a refusal of the reason with the code, nothing delivered, and nothing of the request in the error.
func (r *run) refused(what string, req *notifyv1alpha1.SendRequest, reason string, c connect.Code) notify.Result {
	before := len(r.taken())
	res := r.send(req)
	switch {
	case res.Outcome != notify.Refused:
		r.errorf("%s: want the refusal %s, got outcome %d, %v", what, reason, res.Outcome, res.Err)
		return res
	case res.Reason != reason || code(res.Err) != c:
		r.errorf("%s: want %s %v, got %s %v", what, reason, c, res.Reason, code(res.Err))
	}
	if n := len(r.taken()) - before; n != 0 {
		r.errorf("%s: %d messages reached the provider", what, n)
	}
	secrets := []string{req.GetRecipient()}
	for _, v := range req.GetFields() {
		secrets = append(secrets, v.GetStringValue())
	}
	for _, s := range secrets {
		if len(s) > 3 && strings.Contains(res.Err.Error(), s) {
			r.errorf("%s: the error quotes the request", what)
		}
	}
	return res
}

func (r *run) schema(what string, req *notifyv1alpha1.SendRequest) {
	r.refused(what, req, notify.ReasonSchema, connect.CodeInvalidArgument)
}

func (r *run) content(what string, req *notifyv1alpha1.SendRequest) {
	r.refused(what, req, notify.ReasonContent, connect.CodeFailedPrecondition)
}

// The forms no text may have. The secrets are put together here, so that no scanner of a repository takes them for real ones.
func badLinks() []string {
	return []string{
		"http://example.com/a", "HTTPS://192.0.2.1", "ssh://host", "mailto:someone", "tel:+31000000000", "tg:resolve",
		"www.example", "see example.com", "example.com.", "пример.рф", "xn--e1afmkfd.xn--p1ai", "file.go", "a.example.org/path",
		"person@example.com", "@some_name", "example。com",
	}
}

func badSecrets() []string {
	a := strings.Repeat("A1b2", 12)
	return []string{
		"-----BEGIN " + "PRIVATE KEY-----", "eyJ" + a[:10] + "." + a[:10] + "." + a[:10], "gh" + "p_" + a, "github_" + "pat_" + a,
		"gl" + "pat-" + a, "AK" + "IA" + "ABCDEFGHIJKLMNOP", "xo" + "xb-" + a, "123456789:" + a, "AI" + "za" + a, "s" + "k-" + a,
		"s" + "k_live_" + a, "AGE-SECRET-KEY-" + "1" + a,
	}
}

var cases = []testCase{
	{"capabilities_say_what_the_caller_may_use", func(r *run) {
		ctx, cancel := r.callContext()
		defer cancel()
		res, err := r.c.Capabilities(ctx, connect.NewRequest(&notifyv1alpha1.CapabilitiesRequest{}))
		if err != nil {
			r.fatalf("Capabilities: %w", err)
		}
		m := res.Msg
		var templates, destinations []string
		for _, t := range m.GetTemplates() {
			templates = append(templates, t.GetName())
			urgent := t.GetName() == "kit-urgent"
			if (t.GetUrgency() == notifyv1alpha1.Urgency_URGENCY_URGENT) != urgent || t.GetCounted() != (t.GetName() == "kit-counted") {
				r.errorf("the template %s has a wrong urgency or mark", t.GetName())
			}
			if t.GetName() == "kit-normal" && (t.GetDefaultLocale() != "en" || !slices.Equal(t.GetLocales(), []string{"en", "ru"})) {
				r.errorf("kit-normal: locales %v, default %s", t.GetLocales(), t.GetDefaultLocale())
			}
		}
		for _, d := range m.GetDestinations() {
			destinations = append(destinations, d.GetName())
			if (d.GetKind() == notifyv1alpha1.Kind_KIND_CLASS) != (d.GetName() == "kit-person") {
				r.errorf("the destination %s has a wrong kind", d.GetName())
			}
		}
		if want := []string{"kit-counted", "kit-free", "kit-normal", "kit-urgent"}; !slices.Equal(templates, want) {
			r.errorf("templates %v, want %v: a template of another caller is not named", templates, want)
		}
		if want := []string{"kit-once", "kit-ops", "kit-person"}; !slices.Equal(destinations, want) {
			r.errorf("destinations %v, want %v", destinations, want)
		}
		if m.GetTextLimit() == 0 || m.GetBuild() == "" {
			r.errorf("no text limit or no build")
		}
		for _, a := range r.o.Setup.To {
			if strings.Contains(m.String(), a) {
				r.errorf("Capabilities name an address")
			}
		}
	}},
	{"a_send_is_accepted_and_delivered", func(r *run) {
		d, res := r.accepted(r.normal())
		want := "Kit notice\nbeta has -3 at 2026-03-04 05:06 UTC from 2001:db8::1, tag 0.1.0"
		if strings.TrimRight(d.Text, "\n") != want {
			r.errorf("the text is %q, want %q", d.Text, want)
		}
		if !slices.Equal(d.To, r.o.Setup.To) {
			r.errorf("the message went to %d addresses, not those of the destination", len(d.To))
		}
		if res.Locale != "en" || res.Time.IsZero() {
			r.errorf("locale %q, time %v", res.Locale, res.Time)
		}
	}},
	{"a_locale_is_used_and_never_refused", func(r *run) {
		for asked, used := range map[string]string{"ru": "ru", "RU": "ru", "fr": "en", "": "en", "not a locale": "en"} {
			req := r.normal()
			req.Locale = asked
			d, res := r.accepted(req)
			if res.Locale != used || strings.HasPrefix(d.Text, "Проверка") != (used == "ru") {
				r.errorf("locale %q: used %q, want %q", asked, res.Locale, used)
			}
		}
		req := r.normal()
		req.Locale = strings.Repeat("a", 36)
		r.schema("a locale over its length", req)
	}},
	{"a_repeat_of_a_key_answers_the_first_and_sends_nothing", func(r *run) {
		req := r.normal()
		_, first := r.accepted(req)
		before := len(r.taken())
		second := r.send(req)
		if second.Outcome != notify.Accepted || second.Reference != first.Reference || !second.Time.Equal(first.Time) || second.Locale != first.Locale {
			r.errorf("the repeat answered otherwise: %d %v", second.Outcome, second.Err)
		}
		if len(r.taken()) != before {
			r.errorf("the repeat was sent")
		}
	}},
	{"the_same_key_with_another_request_is_a_conflict", func(r *run) {
		req := r.normal()
		r.accepted(req)
		for what, change := range map[string]func(*notifyv1alpha1.SendRequest){
			"another value":       func(m *notifyv1alpha1.SendRequest) { m.Fields["count"] = number(4) },
			"another destination": func(m *notifyv1alpha1.SendRequest) { m.Destination = "kit-once" },
			"another locale":      func(m *notifyv1alpha1.SendRequest) { m.Locale = "ru" },
		} {
			m := r.normal()
			m.IdempotencyKey = req.IdempotencyKey
			change(m)
			r.refused(what, m, notify.ReasonConflict, connect.CodeAlreadyExists)
		}
	}},
	{"a_key_or_a_name_of_a_wrong_form_is_refused", func(r *run) {
		for _, key := range []string{"", "a@example.com", "a b", "a\nb", strings.Repeat("k", 129)} {
			req := r.normal()
			req.IdempotencyKey = key
			r.schema("the key", req)
		}
		req := r.normal()
		req.IdempotencyKey = (r.id + "-_./:" + strings.Repeat("k", 128))[:128]
		r.accepted(req)
		req = r.normal()
		req.Template = "Not A Name"
		r.schema("a template name", req)
		req = r.normal()
		req.Destination = ""
		r.schema("no destination", req)
	}},
	{"a_missing_or_extra_field_is_refused", func(r *run) {
		req := r.normal()
		delete(req.Fields, "tag")
		r.schema("a missing field", req)
		req = r.normal()
		req.Fields["more"] = str("x")
		r.schema("an extra field", req)
		req = r.normal()
		req.Fields["tag"] = &notifyv1alpha1.Value{}
		r.schema("a field with no value", req)
	}},
	{"a_value_of_a_wrong_type_or_range_is_refused", func(r *run) {
		for name, v := range map[string]*notifyv1alpha1.Value{
			"count": number(101), "host": str("alpha"), "at": str("2026-03-04"), "addr": ip("192.0.2.300"), "tag": number(1),
		} {
			req := r.normal()
			req.Fields[name] = v
			r.schema("the field "+name, req)
		}
		for what, v := range map[string]*notifyv1alpha1.Value{
			"below the range": number(-6), "a type for a number": word("1"),
		} {
			req := r.normal()
			req.Fields["count"] = v
			r.schema(what, req)
		}
		req := r.normal()
		req.Fields["addr"] = ip("fe80::1%eth0")
		r.schema("an address with a zone", req)
		req = r.normal()
		req.Fields["at"] = at(time.Date(3000, 1, 1, 0, 0, 0, 0, time.UTC))
		r.schema("a time out of range", req)
	}},
	{"a_value_outside_its_pattern_or_words_is_refused", func(r *run) {
		for _, v := range []string{"UPPER", "a b", "a\nb", "a\r\nBcc: x", strings.Repeat("a", 21), "a\u202eb"} {
			req := r.normal()
			req.Fields["tag"] = str(v)
			r.content("a string", req)
		}
		req := r.normal()
		req.Fields["host"] = word("gamma")
		r.content("a word that is not listed", req)
		for _, v := range []string{"two\nlines", "a\rb", "a\x00b", "a\u2028b", strings.Repeat("a", 129)} {
			r.content("a line break, a control character or too long", r.free(v))
		}
	}},
	{"every_form_of_a_link_is_refused", func(r *run) {
		for _, v := range badLinks() {
			r.content("the link form "+v[:3], r.free(v))
		}
	}},
	{"every_form_of_a_secret_is_refused", func(r *run) {
		for _, v := range badSecrets() {
			r.content("the secret form "+v[:4], r.free(v))
		}
	}},
	{"an_ip_address_a_version_and_plain_words_are_not_links", func(r *run) {
		for _, v := range []string{
			"192.0.2.1", "2001:db8::1", "::ffff:192.0.2.1", "192.0.2.1:8080", "0.1.0", "v1.27.5", "sha256:0123456789abcdef", "e.g. this",
			"took 3.5s", "14:03", "wait... done",
		} {
			d, _ := r.accepted(r.free(v))
			if !strings.Contains(d.Text, v) {
				r.errorf("%q is not in the text", v)
			}
		}
	}},
	{"an_unknown_or_foreign_template_is_refused", func(r *run) {
		for _, name := range []string{"kit-none", "kit-foreign"} {
			req := r.urgent()
			req.Template = name
			r.refused(name, req, notify.ReasonTemplate, connect.CodeNotFound)
		}
	}},
	{"an_unknown_or_foreign_destination_is_refused", func(r *run) {
		for _, name := range []string{"kit-none", "kit-foreign"} {
			req := r.urgent()
			req.Destination = name
			r.refused(name, req, notify.ReasonDestination, connect.CodeNotFound)
		}
	}},
	{"a_named_destination_takes_no_recipient", func(r *run) {
		req := r.urgent()
		req.Recipient = r.o.Setup.Recipient
		r.schema("a recipient", req)
	}},
	{"a_class_takes_one_recipient_inside_its_rule", func(r *run) {
		r.schema("no recipient", r.toPerson(""))
		for i, bad := range r.o.Setup.Outside {
			res := r.send(r.toPerson(bad))
			if res.Reason != notify.ReasonContent {
				r.errorf("outside recipient %d: %d %q", i, res.Outcome, res.Reason)
			}
		}
		d, _ := r.accepted(r.toPerson(r.o.Setup.Recipient))
		if !slices.Equal(d.To, []string{r.o.Setup.Recipient}) {
			r.errorf("the message did not go to the one recipient")
		}
	}},
	{"a_class_takes_only_its_templates", func(r *run) {
		req := r.normal()
		req.Destination, req.Recipient = "kit-person", r.o.Setup.Recipient
		r.refused("a template of another kind", req, notify.ReasonTemplate, connect.CodeNotFound)
	}},
	{"a_counted_template_is_not_delivered", func(r *run) {
		before := len(r.taken())
		req := r.urgent()
		req.Template = "kit-counted"
		for range 2 {
			if res := r.send(req); res.Outcome != notify.Counted {
				r.fatalf("want counted, got %d %q %v", res.Outcome, res.Reason, res.Err)
			}
		}
		if len(r.taken()) != before {
			r.errorf("a counted template was delivered")
		}
	}},
	{"a_limit_says_how_long_to_wait", func(r *run) {
		req := r.urgent()
		req.Destination = "kit-once"
		r.accepted(req)
		over := r.urgent()
		over.Destination = "kit-once"
		res := r.refused("over the limit", over, notify.ReasonQuota, connect.CodeResourceExhausted)
		if !res.Retry || res.Wait <= 0 || res.Wait > time.Hour {
			r.errorf("retry %v, wait %v", res.Retry, res.Wait)
		}
		// The first key still answers, and the urgencies have limits of their own.
		if again := r.send(req); again.Outcome != notify.Accepted {
			r.errorf("the first key, repeated: %d %q", again.Outcome, again.Reason)
		}
		other := r.normal()
		other.Destination = "kit-once"
		r.accepted(other)
	}},
	{"a_provider_refusal_has_its_reason_and_is_not_remembered", func(r *run) {
		for _, p := range []struct {
			b      Behaviour
			reason string
			code   connect.Code
			retry  bool
		}{
			{Denied, notify.ReasonDenied, connect.CodePermissionDenied, false},
			{Engine, notify.ReasonEngine, connect.CodeUnavailable, true},
		} {
			req := r.urgent()
			r.next(p.b)
			res := r.send(req)
			if res.Outcome != notify.Refused || res.Reason != p.reason || code(res.Err) != p.code || res.Retry != p.retry {
				r.errorf("%s: %d %q %v retry %v", p.b, res.Outcome, res.Reason, code(res.Err), res.Retry)
			}
			r.accepted(req) // the same key sends
		}
	}},
	{"a_quota_of_the_provider_says_how_long_to_wait", func(r *run) {
		req := r.urgent()
		r.next(Quota)
		res := r.send(req)
		if res.Reason != notify.ReasonQuota || !res.Retry || res.Wait <= 0 {
			r.errorf("%d %q retry %v wait %v", res.Outcome, res.Reason, res.Retry, res.Wait)
		}
		r.accepted(req)
	}},
	{"a_message_with_no_reply_is_unknown_and_never_sent_twice", func(r *run) {
		req := r.urgent()
		r.next(Silent)
		before := len(r.taken())
		for range 3 {
			if res := r.send(req); res.Outcome != notify.Unknown || res.Err != nil || res.Locale != "en" {
				r.fatalf("want unknown, got %d %q %v", res.Outcome, res.Reason, res.Err)
			}
		}
		if n := len(r.taken()) - before; n != 1 {
			r.errorf("the provider was given it %d times", n)
		}
	}},
	{"a_caller_that_is_gone_is_told_nothing_of_the_message", func(r *run) {
		ctx, cancel := context.WithCancel(r.ctx)
		cancel()
		if res := notify.Send(ctx, r.c, r.urgent()); res.Outcome != notify.Unknown || res.Reason != "" {
			r.errorf("%d %q", res.Outcome, res.Reason)
		}
	}},
}
