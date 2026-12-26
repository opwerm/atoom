package conformance

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/durationpb"

	"atoom.id/ask"
	askv1alpha1 "atoom.id/ask/gen/atoom/ask/v1alpha1"
)

type testCase struct {
	name string
	run  func(*run)
}

type fields = map[string]*askv1alpha1.Value

func number(n int64) *askv1alpha1.Value {
	return &askv1alpha1.Value{Value: &askv1alpha1.Value_Number{Number: n}}
}

func str(s string) *askv1alpha1.Value {
	return &askv1alpha1.Value{Value: &askv1alpha1.Value_StringValue{StringValue: s}}
}

const digest = "0123abcd"

func (r *run) key() string {
	r.n++
	return fmt.Sprintf("%s/%d", r.id, r.n)
}

// deploy is a good request of kit-deploy.
func (r *run) deploy() *askv1alpha1.AskRequest {
	return &askv1alpha1.AskRequest{
		Destination: "kit-approve", Template: "kit-deploy", IdempotencyKey: r.key(), Fields: fields{"digest": str(digest)},
	}
}

func (r *run) numbers(a, b, c int64) *askv1alpha1.AskRequest {
	return &askv1alpha1.AskRequest{
		Destination: "kit-approve", Template: "kit-number", IdempotencyKey: r.key(), Fields: fields{"a": number(a), "b": number(b), "c": number(c)},
	}
}

func (r *run) ask(req *askv1alpha1.AskRequest) ask.Result {
	ctx, cancel := r.callContext()
	defer cancel()
	return ask.Ask(ctx, r.c, req)
}

func (r *run) posted() []Posted {
	ctx, cancel := r.callContext()
	defer cancel()
	p, err := r.o.Sink.Posted(ctx)
	if err != nil {
		r.fatalf("the sink: %w", err)
	}
	return p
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

// opened asks and wants an open question, which it returns with what the provider was given.
func (r *run) opened(req *askv1alpha1.AskRequest) (ask.Result, Posted) {
	before := len(r.posted())
	res := r.ask(req)
	if res.Outcome != ask.Opened || res.QuestionID == "" {
		r.fatalf("want opened, got outcome %d, reason %q, %v", res.Outcome, res.Reason, res.Err)
	}
	after := r.posted()
	if len(after) != before+1 || after[before].ID != res.QuestionID {
		r.fatalf("want this one question at the provider, got %d more", len(after)-before)
	}
	return res, after[before]
}

func (r *run) press(p Posted, choice int, person string) ask.Verdict {
	ctx, cancel := r.callContext()
	defer cancel()
	v, err := r.o.Sink.Press(ctx, ask.Press{ID: p.ID, Choice: choice, Person: person, Reference: p.Reference})
	if err != nil {
		r.fatalf("the sink: %w", err)
	}
	return v
}

func (r *run) pressed(p Posted, choice int, person string, want ask.Verdict) {
	if v := r.press(p, choice, person); v != want {
		r.errorf("the press of choice %d by %s: %s, want %s", choice, person, v, want)
	}
}

func (r *run) get(id string, wait time.Duration) *askv1alpha1.GetResponse {
	ctx, cancel := r.callContext()
	defer cancel()
	res, err := r.c.Get(ctx, connect.NewRequest(&askv1alpha1.GetRequest{QuestionId: id, Wait: durationpb.New(wait)}))
	if err != nil {
		r.fatalf("Get: %w", err)
	}
	return res.Msg
}

func (r *run) state(id, want string) {
	got := ""
	switch r.get(id, 0).GetState().(type) {
	case *askv1alpha1.GetResponse_Open:
		got = "open"
	case *askv1alpha1.GetResponse_Answered:
		got = "answered"
	case *askv1alpha1.GetResponse_Expired:
		got = "expired"
	case *askv1alpha1.GetResponse_Cancelled:
		got = "cancelled"
	}
	if got != want {
		r.errorf("the state is %q, want %q", got, want)
	}
}

func (r *run) cancel(id string) {
	ctx, cancel := r.callContext()
	defer cancel()
	if _, err := r.c.Cancel(ctx, connect.NewRequest(&askv1alpha1.CancelRequest{QuestionId: id})); err != nil {
		r.fatalf("Cancel: %w", err)
	}
}

// buttonsRemoved waits for the buttons of a question to be removed as ended so.
func (r *run) buttonsRemoved(id, how string) {
	for range 100 {
		for _, p := range r.posted() {
			if p.ID == id && p.Ended != "" {
				if p.Ended != how {
					r.errorf("the buttons were removed as %q, want %q", p.Ended, how)
				}
				return
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	r.errorf("the buttons were not removed (%s)", how)
}

// refused asks and wants a refusal of the reason with the code, and nothing at the provider.
func (r *run) refused(what string, req *askv1alpha1.AskRequest, reason string, c connect.Code) ask.Result {
	before := len(r.posted())
	res := r.ask(req)
	switch {
	case res.Outcome != ask.Refused:
		r.errorf("%s: want the refusal %s, got outcome %d, %v", what, reason, res.Outcome, res.Err)
		return res
	case res.Reason != reason || connect.CodeOf(res.Err) != c:
		r.errorf("%s: want %s %v, got %s %v", what, reason, c, res.Reason, connect.CodeOf(res.Err))
	}
	if n := len(r.posted()) - before; n != 0 {
		r.errorf("%s: %d questions reached the provider", what, n)
	}
	for _, v := range req.GetFields() {
		if s := v.GetStringValue(); len(s) > 3 && strings.Contains(res.Err.Error(), s) {
			r.errorf("%s: the error quotes the request", what)
		}
	}
	return res
}

func (r *run) schema(what string, req *askv1alpha1.AskRequest) {
	r.refused(what, req, ask.ReasonSchema, connect.CodeInvalidArgument)
}

var cases = []testCase{
	{"capabilities_say_what_the_caller_may_use", func(r *run) {
		ctx, cancel := r.callContext()
		defer cancel()
		res, err := r.c.Capabilities(ctx, connect.NewRequest(&askv1alpha1.CapabilitiesRequest{}))
		if err != nil {
			r.fatalf("Capabilities: %w", err)
		}
		m := res.Msg
		var templates, destinations []string
		for _, t := range m.GetTemplates() {
			templates = append(templates, t.GetName())
			if t.GetName() == "kit-number" && !slices.Equal(t.GetAnswers(), []string{"first", "second", "third"}) {
				r.errorf("kit-number: answers %v", t.GetAnswers())
			}
		}
		for _, d := range m.GetDestinations() {
			destinations = append(destinations, d.GetName())
		}
		if want := []string{"kit-deploy", "kit-free", "kit-number", "kit-signin"}; !slices.Equal(templates, want) {
			r.errorf("templates %v, want %v", templates, want)
		}
		if want := []string{"kit-approve", "kit-once"}; !slices.Equal(destinations, want) {
			r.errorf("destinations %v, want %v", destinations, want)
		}
		l := m.GetLimits()
		if l.GetDefaultExpiry().AsDuration() != 5*time.Minute || l.GetMaxExpiry().AsDuration() != 15*time.Minute ||
			l.GetOpenPerCaller() != openPerCaller || l.GetTextLimit() == 0 || m.GetBuild() == "" {
			r.errorf("limits %v, build %q", l, m.GetBuild())
		}
		for _, p := range r.o.Setup.People {
			if strings.Contains(m.String(), `"`+p+`"`) {
				r.errorf("Capabilities name a person")
			}
		}
	}},
	{"three_numbers_and_that_was_not_me", func(r *run) {
		for choice, name := range []string{"first", "second", "third", "not_me"} {
			req := r.numbers(17, 4, 92)
			req.Template = "kit-signin"
			_, p := r.opened(req)
			if !slices.Equal(p.Labels, []string{"17", "4", "92", "No, that was not me"}) {
				r.fatalf("the buttons are %v", p.Labels)
			}
			r.pressed(p, choice, r.o.Setup.People[0], ask.Taken)
			if got := r.get(p.ID, 0).GetAnswered().GetChoice(); got != name {
				r.errorf("button %d is answered as %q, want %q", choice, got, name)
			}
		}
	}},
	{"a_question_is_opened_and_answered", func(r *run) {
		start := time.Now()
		res, p := r.opened(r.deploy())
		if p.Text != "Deploy "+digest+"?" || !slices.Equal(p.Labels, []string{"Yes", "No"}) {
			r.errorf("the provider was given %q with %v", p.Text, p.Labels)
		}
		if d := res.ExpiresAt.Sub(start); d < 4*time.Minute || d > 6*time.Minute {
			r.errorf("the default expiry is not 5 minutes: %v", d)
		}
		if len(res.QuestionID) != 22 {
			r.errorf("an id of %d characters", len(res.QuestionID))
		}
		r.state(res.QuestionID, "open")
		r.pressed(p, 1, r.o.Setup.People[1], ask.Taken)
		ctx, cancel := r.callContext()
		defer cancel()
		reply, ok := ask.Await(ctx, r.c, res.QuestionID)
		if !ok || reply.Choice != "no" || reply.Person != r.o.Setup.People[1] || reply.Reference != p.Reference || reply.At.IsZero() {
			r.errorf("the answer is %v %q %q", ok, reply.Choice, reply.Person)
		}
		r.buttonsRemoved(res.QuestionID, "answered")
	}},
	{"a_locale_is_used_and_never_refused", func(r *run) {
		req := r.deploy()
		req.Locale = "ru"
		res, p := r.opened(req)
		if res.Locale != "ru" || p.Labels[0] != "Да" || !strings.HasPrefix(p.Text, "Выкатить") {
			r.errorf("%q %q %v", res.Locale, p.Text, p.Labels)
		}
		r.cancel(res.QuestionID)
		req = r.deploy()
		req.Locale = "fr"
		res, _ = r.opened(req)
		if res.Locale != "en" {
			r.errorf("locale %q", res.Locale)
		}
		r.cancel(res.QuestionID)
	}},
	{"only_a_listed_person_answers", func(r *run) {
		res, p := r.opened(r.deploy())
		r.pressed(p, 0, r.o.Setup.Outsider, ask.NotListed)
		r.pressed(p, 0, "", ask.NotListed)
		r.state(res.QuestionID, "open")
		r.pressed(p, 0, r.o.Setup.People[0], ask.Taken)
		r.state(res.QuestionID, "answered")
	}},
	{"a_press_of_no_offered_choice_or_of_another_message_changes_nothing", func(r *run) {
		res, p := r.opened(r.deploy())
		for _, choice := range []int{-1, 2, 99} {
			r.pressed(p, choice, r.o.Setup.People[0], ask.Unrecognized)
		}
		other := p
		other.Reference = p.Reference + "x"
		r.pressed(other, 0, r.o.Setup.People[0], ask.Unrecognized)
		other = p
		other.ID = "AAAAAAAAAAAAAAAAAAAAAA"
		r.pressed(other, 0, r.o.Setup.People[0], ask.Unrecognized)
		r.state(res.QuestionID, "open")
		r.cancel(res.QuestionID)
	}},
	{"a_question_is_answered_once", func(r *run) {
		res, p := r.opened(r.deploy())
		r.pressed(p, 1, r.o.Setup.People[0], ask.Taken)
		r.pressed(p, 0, r.o.Setup.People[1], ask.TooLate)
		r.pressed(p, 1, r.o.Setup.People[0], ask.TooLate)
		a := r.get(res.QuestionID, 0).GetAnswered()
		if a.GetChoice() != "no" || a.GetPerson() != r.o.Setup.People[0] {
			r.errorf("the answer changed: %q %q", a.GetChoice(), a.GetPerson())
		}
		r.cancel(res.QuestionID) // of an ended question: nothing changes
		r.state(res.QuestionID, "answered")
	}},
	{"a_number_can_be_the_label", func(r *run) {
		res, p := r.opened(r.numbers(7, 42, 999))
		if !slices.Equal(p.Labels, []string{"7", "42", "999"}) {
			r.errorf("labels %v", p.Labels)
		}
		r.pressed(p, 2, r.o.Setup.People[0], ask.Taken)
		if c := r.get(res.QuestionID, 0).GetAnswered().GetChoice(); c != "third" {
			r.errorf("choice %q", c)
		}
		r.refused("two equal numbers", r.numbers(5, 5, 6), ask.ReasonContent, connect.CodeFailedPrecondition)
		r.schema("a number of four digits", r.numbers(1000, 2, 3))
	}},
	{"a_wrong_request_is_refused", func(r *run) {
		for what, change := range map[string]func(*askv1alpha1.AskRequest){
			"a missing field":     func(m *askv1alpha1.AskRequest) { m.Fields = nil },
			"an extra field":      func(m *askv1alpha1.AskRequest) { m.Fields["more"] = str("x") },
			"a wrong type":        func(m *askv1alpha1.AskRequest) { m.Fields["digest"] = number(1) },
			"an expiry too long":  func(m *askv1alpha1.AskRequest) { m.ExpiresIn = durationpb.New(15*time.Minute + time.Second) },
			"an expiry too short": func(m *askv1alpha1.AskRequest) { m.ExpiresIn = durationpb.New(time.Millisecond) },
			"a negative expiry":   func(m *askv1alpha1.AskRequest) { m.ExpiresIn = durationpb.New(-time.Minute) },
			"no key":              func(m *askv1alpha1.AskRequest) { m.IdempotencyKey = "" },
			"a key with an at":    func(m *askv1alpha1.AskRequest) { m.IdempotencyKey = "a@example.com" },
			"no destination":      func(m *askv1alpha1.AskRequest) { m.Destination = "" },
			"a long locale":       func(m *askv1alpha1.AskRequest) { m.Locale = strings.Repeat("a", 36) },
		} {
			m := r.deploy()
			change(m)
			r.schema(what, m)
		}
		m := r.deploy()
		m.ExpiresIn = durationpb.New(15 * time.Minute)
		res, _ := r.opened(m)
		r.cancel(res.QuestionID)
		m = r.deploy()
		m.Fields["digest"] = str("main")
		r.refused("a value outside its pattern", m, ask.ReasonContent, connect.CodeFailedPrecondition)
		for _, v := range []string{"http://example.com", "example.com", "www.example", "-----BEGIN " + "PRIVATE KEY-----", "a\nb"} {
			m = r.deploy()
			m.Template, m.Fields = "kit-free", fields{"free": str(v)}
			r.refused("a link or a secret", m, ask.ReasonContent, connect.CodeFailedPrecondition)
		}
	}},
	{"an_unknown_or_foreign_template_or_destination_is_refused", func(r *run) {
		for _, name := range []string{"kit-none", "kit-foreign"} {
			m := r.deploy()
			m.Template = name
			r.refused("the template "+name, m, ask.ReasonTemplate, connect.CodeNotFound)
			m = r.deploy()
			m.Destination = name
			r.refused("the destination "+name, m, ask.ReasonDestination, connect.CodeNotFound)
		}
	}},
	{"a_repeat_of_a_key_asks_nothing", func(r *run) {
		req := r.deploy()
		res, p := r.opened(req)
		before := len(r.posted())
		again := r.ask(req)
		if again.Outcome != ask.Opened || again.QuestionID != res.QuestionID || !again.ExpiresAt.Equal(res.ExpiresAt) || len(r.posted()) != before {
			r.errorf("the repeat: %d %q", again.Outcome, again.Reason)
		}
		other := r.deploy()
		other.IdempotencyKey = req.IdempotencyKey
		other.Fields["digest"] = str("ffff")
		r.refused("the key with another digest", other, ask.ReasonConflict, connect.CodeAlreadyExists)
		r.pressed(p, 0, r.o.Setup.People[0], ask.Taken)
		if again := r.ask(req); again.QuestionID != res.QuestionID {
			r.errorf("the repeat after the answer opened another question")
		}
	}},
	{"a_cancelled_question_takes_no_answer", func(r *run) {
		res, p := r.opened(r.deploy())
		r.cancel(res.QuestionID)
		r.pressed(p, 0, r.o.Setup.People[0], ask.TooLate)
		r.state(res.QuestionID, "cancelled")
		ctx, cancel := r.callContext()
		defer cancel()
		if _, ok := ask.Await(ctx, r.c, res.QuestionID); ok {
			r.errorf("a cancelled question said yes")
		}
		r.buttonsRemoved(res.QuestionID, "cancelled")
	}},
	{"an_expired_question_takes_no_answer", func(r *run) {
		m := r.deploy()
		m.ExpiresIn = durationpb.New(time.Second)
		res, p := r.opened(m)
		if a := r.get(res.QuestionID, 10*time.Second); a.GetExpired() == nil {
			r.errorf("a wait over the expiry: %v", a)
		}
		r.pressed(p, 0, r.o.Setup.People[0], ask.TooLate)
		r.state(res.QuestionID, "expired")
		r.buttonsRemoved(res.QuestionID, "expired")
	}},
	{"get_waits_for_the_answer", func(r *run) {
		res, p := r.opened(r.deploy())
		start := time.Now()
		if r.get(res.QuestionID, 200*time.Millisecond).GetOpen() == nil || time.Since(start) < 200*time.Millisecond {
			r.errorf("a wait with no answer did not wait")
		}
		done := make(chan ask.Reply, 1)
		ctx, cancel := r.callContext()
		defer cancel()
		go func() {
			reply, _ := ask.Await(ctx, r.c, res.QuestionID)
			done <- reply
		}()
		time.Sleep(200 * time.Millisecond)
		r.pressed(p, 0, r.o.Setup.People[0], ask.Taken)
		select {
		case reply := <-done:
			if reply.Choice != "yes" {
				r.errorf("choice %q", reply.Choice)
			}
		case <-time.After(10 * time.Second):
			r.errorf("the wait did not end with the answer")
		}
	}},
	{"an_unknown_question_is_absent", func(r *run) {
		ctx, cancel := r.callContext()
		defer cancel()
		for id, want := range map[string]string{
			"AAAAAAAAAAAAAAAAAAAAAA": ask.ReasonAbsent, "short": ask.ReasonSchema, strings.Repeat("A", 23): ask.ReasonSchema,
		} {
			_, gerr := r.c.Get(ctx, connect.NewRequest(&askv1alpha1.GetRequest{QuestionId: id}))
			_, cerr := r.c.Cancel(ctx, connect.NewRequest(&askv1alpha1.CancelRequest{QuestionId: id}))
			for _, err := range []error{gerr, cerr} {
				if err == nil || ask.Classify(err).Reason != want {
					r.errorf("an id of %d characters: %v, want %s", len(id), err, want)
				}
			}
			if _, ok := ask.Await(ctx, r.c, id); ok {
				r.errorf("an unknown question said yes")
			}
		}
		res, _ := r.opened(r.deploy())
		_, err := r.c.Get(ctx, connect.NewRequest(&askv1alpha1.GetRequest{QuestionId: res.QuestionID, Wait: durationpb.New(61 * time.Second)}))
		if ask.Classify(err).Reason != ask.ReasonSchema {
			r.errorf("a wait over the limit: %v", err)
		}
		r.cancel(res.QuestionID)
	}},
	{"a_question_with_no_reply_is_unknown_and_opens_nothing", func(r *run) {
		req := r.deploy()
		r.next(Silent)
		before := len(r.posted())
		for range 2 {
			if res := r.ask(req); res.Outcome != ask.Unknown || res.Err != nil || res.QuestionID != "" {
				r.fatalf("want unknown, got %d %q %v", res.Outcome, res.Reason, res.Err)
			}
		}
		all := r.posted()
		if len(all) != before+1 {
			r.fatalf("the provider was given it %d times", len(all)-before)
		}
		p := all[before]
		r.pressed(p, 0, r.o.Setup.People[0], ask.Unrecognized)
		ctx, cancel := r.callContext()
		defer cancel()
		if _, ok := ask.Await(ctx, r.c, p.ID); ok {
			r.errorf("a question with no reply said yes")
		}
	}},
	{"a_provider_refusal_has_its_reason_and_is_not_remembered", func(r *run) {
		for _, p := range []struct {
			b      Behaviour
			reason string
			code   connect.Code
			retry  bool
		}{
			{Denied, ask.ReasonDenied, connect.CodePermissionDenied, false},
			{Engine, ask.ReasonEngine, connect.CodeUnavailable, true},
		} {
			req := r.deploy()
			r.next(p.b)
			res := r.ask(req)
			if res.Outcome != ask.Refused || res.Reason != p.reason || connect.CodeOf(res.Err) != p.code || res.Retry != p.retry {
				r.errorf("%s: %d %q retry %v", p.b, res.Outcome, res.Reason, res.Retry)
			}
			ok, _ := r.opened(req)
			r.cancel(ok.QuestionID)
		}
	}},
	{"a_quota_of_the_provider_says_how_long_to_wait", func(r *run) {
		req := r.deploy()
		r.next(Quota)
		res := r.ask(req)
		if res.Reason != ask.ReasonQuota || !res.Retry || res.Wait <= 0 {
			r.errorf("%d %q wait %v", res.Outcome, res.Reason, res.Wait)
		}
		ok, _ := r.opened(req)
		r.cancel(ok.QuestionID)
	}},
	{"a_limit_of_a_destination_says_how_long_to_wait", func(r *run) {
		req := r.deploy()
		req.Destination = "kit-once"
		res, _ := r.opened(req)
		r.cancel(res.QuestionID)
		over := r.deploy()
		over.Destination = "kit-once"
		got := r.refused("over the limit", over, ask.ReasonQuota, connect.CodeResourceExhausted)
		if !got.Retry || got.Wait <= 0 {
			r.errorf("retry %v, wait %v", got.Retry, got.Wait)
		}
	}},
	{"too_many_open_questions_is_busy", func(r *run) {
		var ids []string
		for range openPerCaller {
			res, _ := r.opened(r.deploy())
			ids = append(ids, res.QuestionID)
		}
		got := r.refused("one too many", r.deploy(), ask.ReasonBusy, connect.CodeResourceExhausted)
		if !got.Retry {
			r.errorf("busy is not marked for a retry")
		}
		for _, id := range ids {
			r.cancel(id)
		}
		res, _ := r.opened(r.deploy())
		r.cancel(res.QuestionID)
	}},
}
