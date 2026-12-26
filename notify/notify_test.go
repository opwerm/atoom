package notify_test

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/common/refusal"
	"atoom.id/notify"
	notifyv1alpha1 "atoom.id/notify/gen/atoom/notify/v1alpha1"
	"atoom.id/sentence"
)

type driver struct {
	mu      sync.Mutex
	sent    []notify.Message
	fail    func(notify.Message) error
	refused int
}

func (*driver) TextLimit() int                  { return 200 }
func (*driver) CheckDestination([]string) error { return nil }
func (*driver) CheckClass(notify.Class) error   { return nil }
func (*driver) Recipient(_ notify.Class, s string) (string, bool) {
	return s, strings.HasPrefix(s, "r-")
}

func (d *driver) Send(_ context.Context, m notify.Message) (notify.Receipt, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.fail != nil {
		if err := d.fail(m); err != nil {
			return notify.Receipt{}, err
		}
	}
	d.sent = append(d.sent, m)
	return notify.Receipt{Reference: "ref", Refused: d.refused}, nil
}

func (d *driver) texts() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []string
	for _, m := range d.sent {
		out = append(out, strings.Join(m.To, ",")+": "+m.Text)
	}
	d.sent = nil
	return out
}

type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *clock) add(d time.Duration) { c.mu.Lock(); defer c.mu.Unlock(); c.now = c.now.Add(d) }

type callerKey struct{}

func as(caller string) context.Context {
	return context.WithValue(context.Background(), callerKey{}, caller)
}

const me, you = "uid:1", "uid:2"

func rate(n int) sentence.Rate { return sentence.Rate{Count: n, Per: sentence.Duration(time.Hour)} }

func config(t *testing.T) notify.Config {
	t.Helper()
	lo, hi := int64(0), int64(1000)
	tpl := func(urgency, text string) notify.Template {
		return notify.Template{Urgency: urgency, Callers: []string{me, you}, Template: sentence.Template{Text: map[string]string{"en": text}}}
	}
	beat := tpl("normal", "alive {started_anew}")
	beat.Fields = map[string]sentence.FieldSpec{notify.HeartbeatField: {Type: sentence.TypeNumber, Min: &lo, Max: &hi}}
	urgent := tpl("urgent", "urgent")
	urgent.Also = "second"
	counted := tpl("normal", "c")
	counted.Counted, counted.Text = true, nil
	return notify.Config{
		Templates: map[string]notify.Template{
			"job": tpl("normal", "job done"), "missed": tpl("urgent", "no job"), "alarm": urgent, "beat": beat, "ping": counted,
		},
		Destinations: map[string]notify.Destination{
			"ops":    {To: []string{"ops"}, Callers: []string{me, you}, Rates: notify.Rates{Normal: rate(2), Urgent: rate(1)}},
			"second": {To: []string{"second"}},
		},
		Classes: map[string]notify.Class{
			"person": {Callers: []string{me, you}, Templates: []string{"job"}, Recipient: rate(1)},
		},
		Probe:     notify.Probe{Recipients: rate(3), Refusals: rate(2)},
		Expected:  []notify.Expected{{Template: "ping", Caller: me, Every: sentence.Duration(time.Hour), Notice: "missed", Destination: "ops"}},
		StateFile: filepath.Join(t.TempDir(), "state"),
	}
}

type rig struct {
	s   *notify.Service
	d   *driver
	c   *clock
	log *bytes.Buffer
	n   int
}

func start(t *testing.T, cfg notify.Config, c *clock) *rig {
	t.Helper()
	r := &rig{d: &driver{}, c: c, log: &bytes.Buffer{}}
	var err error
	r.s, err = notify.New(notify.Options{
		Config: cfg, Driver: r.d, Build: "test", Now: c.Now, Logger: slog.New(slog.NewTextHandler(r.log, nil)),
		Caller: func(ctx context.Context) (string, bool) { v, ok := ctx.Value(callerKey{}).(string); return v, ok },
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func newClock() *clock { return &clock{now: time.Unix(1_000_000, 0)} }

// send returns "accepted", "unknown", "counted" or the reason of the refusal.
func (r *rig) send(ctx context.Context, destination, template, recipient, key string) string {
	if key == "" {
		r.n++
		key = "auto" + strconv.Itoa(r.n)
	}
	res, err := r.s.Send(ctx, connect.NewRequest(&notifyv1alpha1.SendRequest{
		Destination: destination, Template: template, Recipient: recipient, IdempotencyKey: key,
	}))
	switch {
	case err != nil:
		return reasonOf(err)
	case res.Msg.GetAccepted() != nil:
		return "accepted"
	case res.Msg.GetUnknown() != nil:
		return "unknown"
	}
	return "counted"
}

func want(t *testing.T, got, wanted string) {
	t.Helper()
	if got != wanted {
		t.Errorf("%s, want %s", got, wanted)
	}
}

func TestAConfigurationThatIsRefusedAtStart(t *testing.T) {
	for name, change := range map[string]func(*notify.Config){
		"no template": func(c *notify.Config) { c.Templates = nil },
		"no urgency":  func(c *notify.Config) { x := c.Templates["job"]; x.Urgency = ""; c.Templates["job"] = x },
		"a link": func(c *notify.Config) {
			x := c.Templates["job"]
			x.Text = map[string]string{"en": "www.example"}
			c.Templates["job"] = x
		},
		"a second destination, not urgent": func(c *notify.Config) { x := c.Templates["job"]; x.Also = "second"; c.Templates["job"] = x },
		"a second destination that is not": func(c *notify.Config) { x := c.Templates["alarm"]; x.Also = "none"; c.Templates["alarm"] = x },
		"a destination without address":    func(c *notify.Config) { c.Destinations["ops"] = notify.Destination{} },
		"a class of a missing template":    func(c *notify.Config) { c.Classes["person"] = notify.Class{Templates: []string{"none"}} },
		"a class named as a destination":   func(c *notify.Config) { c.Classes["ops"] = c.Classes["person"] },
		"an expected notice with a field":  func(c *notify.Config) { c.Expected[0].Notice = "beat" },
		"an expected caller that may not":  func(c *notify.Config) { c.Expected[0].Caller = "uid:9" },
		"expected without a state file":    func(c *notify.Config) { c.StateFile = "" },
		"a heartbeat without its field": func(c *notify.Config) {
			c.Heartbeat = &notify.Heartbeat{Template: "job", Destination: "ops", Every: sentence.Duration(time.Hour)}
		},
	} {
		cfg := config(t)
		change(&cfg)
		if _, err := notify.New(notify.Options{Config: cfg, Driver: &driver{}}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestWhoMayUseWhat(t *testing.T) {
	r := start(t, config(t), newClock())
	want(t, r.send(context.Background(), "ops", "job", "", ""), notify.ReasonTemplate)
	want(t, r.send(as("uid:3"), "ops", "job", "", ""), notify.ReasonTemplate)
	want(t, r.send(as(me), "second", "job", "", ""), notify.ReasonDestination)
	want(t, r.send(as(me), "ops", "job", "r-1", ""), notify.ReasonSchema)
	want(t, r.send(as(me), "person", "job", "", ""), notify.ReasonSchema)
	want(t, r.send(as(me), "person", "alarm", "r-1", ""), notify.ReasonTemplate)
	res, err := r.s.Capabilities(as("uid:3"), connect.NewRequest(&notifyv1alpha1.CapabilitiesRequest{}))
	if err != nil || len(res.Msg.GetTemplates()) != 0 || len(res.Msg.GetDestinations()) != 0 {
		t.Error("a stranger sees something", res, err)
	}
	if len(r.d.texts()) != 0 {
		t.Error("something was sent")
	}
}

func TestNormalAndUrgentAndCallersHaveTheirOwnLimits(t *testing.T) {
	r := start(t, config(t), newClock())
	want(t, r.send(as(me), "ops", "job", "", ""), "accepted")
	want(t, r.send(as(me), "ops", "job", "", ""), "accepted")
	want(t, r.send(as(me), "ops", "job", "", "k"), notify.ReasonQuota)
	want(t, r.send(as(me), "ops", "alarm", "", ""), "accepted")
	want(t, r.send(as(you), "ops", "job", "", ""), "accepted")
	// A refusal is not remembered: the same key passes later.
	r.c.add(time.Hour)
	want(t, r.send(as(me), "ops", "job", "", "k"), "accepted")
}

func TestTheSecondDestinationOfAnUrgentTemplate(t *testing.T) {
	r := start(t, config(t), newClock())
	r.d.fail = func(m notify.Message) error {
		if m.To[0] == "second" {
			return notify.Refuse(notify.ReasonDenied, 0)
		}
		return nil
	}
	want(t, r.send(as(me), "ops", "alarm", "", ""), "accepted")
	if !strings.Contains(r.log.String(), "the second destination failed") {
		t.Error("not logged")
	}
	r.d.fail = nil
	r.d.texts()
	r.c.add(time.Hour)
	want(t, r.send(as(me), "ops", "alarm", "", ""), "accepted")
	if got := r.d.texts(); len(got) != 2 {
		t.Error(got)
	}
}

func TestIdempotency(t *testing.T) {
	r := start(t, config(t), newClock())
	want(t, r.send(as(me), "ops", "job", "", "k"), "accepted")
	want(t, r.send(as(me), "ops", "job", "", "k"), "accepted")
	want(t, r.send(as(me), "ops", "alarm", "", "k"), notify.ReasonConflict)
	want(t, r.send(as(you), "ops", "job", "", "k"), "accepted")
	if got := r.d.texts(); len(got) != 2 {
		t.Error(got)
	}
	// An error of no kind is unknown, and is not tried again.
	r.d.fail = func(notify.Message) error { return context.DeadlineExceeded }
	r.c.add(time.Hour)
	want(t, r.send(as(me), "ops", "job", "", "u"), "unknown")
	r.d.fail = nil
	want(t, r.send(as(me), "ops", "job", "", "u"), "unknown")
	if got := r.d.texts(); len(got) != 0 {
		t.Error("sent again", got)
	}
	r.c.add(notify.DefaultKeyMemory)
	want(t, r.send(as(me), "ops", "job", "", "u"), "accepted")
}

func TestAClassLimitsRecipientsAndProbes(t *testing.T) {
	r := start(t, config(t), newClock())
	want(t, r.send(as(me), "person", "job", "r-1", ""), "accepted")
	want(t, r.send(as(me), "person", "job", "r-1", ""), notify.ReasonQuota)
	want(t, r.send(as(me), "person", "job", "r-2", ""), "accepted")
	want(t, r.send(as(me), "person", "job", "r-3", ""), "accepted")
	// The limit on different recipients.
	want(t, r.send(as(me), "person", "job", "r-4", ""), notify.ReasonQuota)
	want(t, r.send(as(you), "person", "job", "r-4", ""), "accepted")
	// The limit on refusals: after two, nothing of this caller to a class is looked at.
	want(t, r.send(as(you), "person", "job", "bad", ""), notify.ReasonContent)
	want(t, r.send(as(you), "person", "job", "bad", ""), notify.ReasonContent)
	want(t, r.send(as(you), "person", "job", "bad", ""), notify.ReasonQuota)
	want(t, r.send(as(you), "person", "job", "r-5", ""), notify.ReasonQuota)
	want(t, r.send(as(you), "ops", "job", "", ""), "accepted")
	for _, secret := range []string{"r-1", "r-4", "bad", "job done"} {
		if strings.Contains(r.log.String(), secret) {
			t.Errorf("the log holds %q", secret)
		}
	}
}

func TestANameThatIsNotConfiguredIsNotLogged(t *testing.T) {
	r := start(t, config(t), newClock())
	want(t, r.send(as(me), "my-own-words", "job", "", "my-own-key"), notify.ReasonDestination)
	want(t, r.send(as(me), "ops", "my-other-words", "", ""), notify.ReasonTemplate)
	if strings.Contains(r.log.String(), "my-") {
		t.Error(r.log)
	}
}

func TestAnExpectedTemplateThatDoesNotComeIsNoticed(t *testing.T) {
	cfg, c := config(t), newClock()
	ctx := context.Background()
	r := start(t, cfg, c)
	r.s.RunDue(ctx)
	c.add(59 * time.Minute)
	want(t, r.send(as(me), "ops", "ping", "", ""), "counted")
	c.add(59 * time.Minute)
	r.s.RunDue(ctx)
	if got := r.d.texts(); len(got) != 0 {
		t.Fatal("too early", got)
	}
	// The limits of a caller do not hold the service's own notice back.
	want(t, r.send(as(me), "ops", "alarm", "", ""), "accepted")
	r.d.texts()
	c.add(time.Minute)
	r.s.RunDue(ctx)
	r.s.RunDue(ctx)
	if got := r.d.texts(); len(got) != 1 || got[0] != "ops: no job" {
		t.Fatal(got)
	}
	// A restart keeps the timer: the file holds the last call.
	c.add(time.Hour)
	again := start(t, cfg, c)
	again.s.RunDue(ctx)
	if got := again.d.texts(); len(got) != 1 {
		t.Fatal("after a restart", got)
	}
	if fi, err := os.Stat(cfg.StateFile); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatal(fi, err)
	}
}

func TestANoticeThatDidNotGoOutIsTriedAgain(t *testing.T) {
	c := newClock()
	r := start(t, config(t), c)
	r.d.fail = func(notify.Message) error { return notify.Refuse(notify.ReasonEngine, 0) }
	c.add(time.Hour)
	r.s.RunDue(context.Background())
	r.d.fail = nil
	c.add(5 * time.Minute)
	r.s.RunDue(context.Background())
	if got := r.d.texts(); len(got) != 1 {
		t.Fatal(got)
	}
}

// A notice that is tried again does not go to the second destination a second time.
func TestAMissedNoticeGoesToTheSecondDestinationOnce(t *testing.T) {
	cfg, c := config(t), newClock()
	cfg.Expected[0].Notice = "alarm"
	r := start(t, cfg, c)
	down := true
	var second int
	r.d.fail = func(m notify.Message) error {
		if m.To[0] == "second" {
			second++
			return nil
		}
		if down {
			return notify.Refuse(notify.ReasonEngine, 0)
		}
		return nil
	}
	c.add(time.Hour)
	for range 4 {
		r.s.RunDue(context.Background())
		c.add(5 * time.Minute)
	}
	down = false
	r.s.RunDue(context.Background())
	if second != 1 {
		t.Fatal("the second destination got it", second, "times")
	}
	// The next absence is told to both again.
	c.add(2 * time.Hour)
	r.s.RunDue(context.Background())
	want(t, strconv.Itoa(second), "2")
}

// hanging takes every message but those of one text, which wait until they are released.
type hanging struct {
	driver
	release chan struct{}
}

func (d *hanging) Send(ctx context.Context, m notify.Message) (notify.Receipt, error) {
	if m.Text == "no job" {
		<-d.release
	}
	return d.driver.Send(ctx, m)
}

func TestASlowNoticeHoldsUpNeitherTheStateFileNorTheHeartbeat(t *testing.T) {
	cfg, c := config(t), newClock()
	cfg.Heartbeat = &notify.Heartbeat{Template: "beat", Destination: "ops", Every: sentence.Duration(time.Hour)}
	d := &hanging{release: make(chan struct{})}
	s, err := notify.New(notify.Options{Config: cfg, Driver: d, Now: c.Now, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	c.add(time.Hour)
	ticked := make(chan struct{})
	go func() {
		defer close(ticked)
		s.Tick(context.Background())
		c.add(time.Hour)
		s.Tick(context.Background()) // the notice is still on its way, and is not started twice
	}()
	select {
	case <-ticked:
	case <-time.After(5 * time.Second):
		t.Fatal("the loop waits for the notice")
	}
	if _, err := os.Stat(cfg.StateFile); err != nil {
		t.Error(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	var got []string
	for len(got) == 0 && time.Now().Before(deadline) {
		got = d.texts()
		time.Sleep(time.Millisecond)
	}
	if len(got) == 0 || !strings.HasPrefix(got[0], "ops: alive") {
		t.Fatal("no heartbeat", got)
	}
	close(d.release)
	s.Settle()
	n := 0
	for _, m := range append(got, d.texts()...) {
		if m == "ops: no job" {
			n++
		}
	}
	want(t, strconv.Itoa(n), "1")
}

// busy holds every notice "no job" until released, and counts how many are on their way.
type busy struct {
	driver
	release chan struct{}
	on      atomic.Int32
	all     atomic.Int32
}

func (d *busy) Send(ctx context.Context, m notify.Message) (notify.Receipt, error) {
	if m.Text == "no job" {
		d.on.Add(1)
		d.all.Add(1)
		defer d.on.Add(-1)
		<-d.release
	}
	return d.driver.Send(ctx, m)
}

func TestManyDueNoticesGoOutAFewAtATime(t *testing.T) {
	cfg, c := config(t), newClock()
	cfg.Heartbeat = &notify.Heartbeat{Template: "beat", Destination: "ops", Every: sentence.Duration(time.Hour)}
	cfg.Expected = nil
	const n = 12
	for i := range n {
		name := "ping" + strconv.Itoa(i)
		cfg.Templates[name] = cfg.Templates["ping"]
		cfg.Expected = append(cfg.Expected, notify.Expected{Template: name, Caller: me, Every: sentence.Duration(time.Hour), Notice: "missed", Destination: "ops"})
	}
	d := &busy{release: make(chan struct{})}
	s, err := notify.New(notify.Options{Config: cfg, Driver: d, Now: c.Now, Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	c.add(time.Hour)
	s.Tick(context.Background())
	// The heartbeat does not wait behind the notices.
	var got []string
	deadline := time.Now().Add(5 * time.Second)
	for (len(got) == 0 || d.on.Load() < 2) && time.Now().Before(deadline) {
		got = append(got, d.texts()...)
		time.Sleep(time.Millisecond)
	}
	if len(got) == 0 || !strings.HasPrefix(got[0], "ops: alive") {
		t.Error("no heartbeat", got)
	}
	time.Sleep(200 * time.Millisecond)
	want(t, strconv.Itoa(int(d.on.Load())), "2")
	close(d.release)
	s.Settle()
	want(t, strconv.Itoa(int(d.all.Load())), strconv.Itoa(n))
}

func TestTheHeartbeatSaysWhatStartedAnew(t *testing.T) {
	for name, content := range map[string]string{"missing": "", "damaged": "{", "future": `{"last":{"ping uid:1":99999999999}}`, "kept": `{"last":{"ping uid:1":999999}}`} {
		t.Run(name, func(t *testing.T) {
			cfg, c := config(t), newClock()
			cfg.Heartbeat = &notify.Heartbeat{Template: "beat", Destination: "ops", Every: sentence.Duration(time.Minute)}
			if content != "" {
				if err := os.WriteFile(cfg.StateFile, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			r := start(t, cfg, c)
			r.s.RunDue(context.Background())
			if got := r.d.texts(); len(got) != 0 {
				t.Fatal("at once", got)
			}
			c.add(90 * time.Second)
			r.s.RunDue(context.Background())
			wanted := "ops: alive 1"
			if name == "kept" {
				wanted = "ops: alive 0"
			}
			if got := r.d.texts(); len(got) != 1 || got[0] != wanted {
				t.Fatal(got)
			}
			// The interval is counted from the start, whatever was late.
			c.add(30 * time.Second)
			r.s.RunDue(context.Background())
			if got := r.d.texts(); len(got) != 1 {
				t.Fatal("the second", got)
			}
		})
	}
}

func TestSendsAtOnceAreLimited(t *testing.T) {
	release, entered := make(chan struct{}), make(chan struct{}, 1)
	d := &driver{fail: func(notify.Message) error { entered <- struct{}{}; <-release; return nil }}
	s, err := notify.New(notify.Options{
		Config: config(t), Driver: d, Sends: 1, Logger: slog.New(slog.DiscardHandler),
		Caller: func(context.Context) (string, bool) { return me, true },
	})
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{s: s}
	done := make(chan string)
	go func() { done <- r.send(context.Background(), "ops", "job", "", "a") }()
	<-entered
	want(t, (&rig{s: s}).send(context.Background(), "ops", "job", "", "b"), notify.ReasonQuota)
	close(release)
	want(t, <-done, "accepted")
}

func reasonOf(err error) string {
	reason, _ := refusal.Reason(err)
	return reason
}

// A driver is told the urgency of the template, so that a normal notice can be sent silently.
func TestADriverIsToldTheUrgency(t *testing.T) {
	r := start(t, config(t), newClock())
	want(t, r.send(as(me), "ops", "job", "", ""), "accepted")
	want(t, r.send(as(me), "ops", "alarm", "", ""), "accepted")
	var urgent []bool
	for _, m := range r.d.sent {
		urgent = append(urgent, m.Urgent)
	}
	if len(urgent) != 3 || urgent[0] || !urgent[1] || !urgent[2] {
		t.Error(urgent)
	}
}

func TestARetryDoesNotSendToTheSecondDestinationAgain(t *testing.T) {
	r := start(t, config(t), newClock())
	fail := true
	r.d.fail = func(m notify.Message) error {
		if m.To[0] == "ops" && fail {
			return notify.Refuse(notify.ReasonEngine, 0)
		}
		return nil
	}
	want(t, r.send(as(me), "ops", "alarm", "", "k"), notify.ReasonEngine)
	if got := r.d.texts(); len(got) != 1 || got[0] != "second: urgent" {
		t.Fatal(got)
	}
	fail = false
	r.c.add(time.Hour)
	want(t, r.send(as(me), "ops", "alarm", "", "k"), "accepted")
	if got := r.d.texts(); len(got) != 1 || got[0] != "ops: urgent" {
		t.Fatal(got)
	}
}

func TestRefusedRecipientsAreCounted(t *testing.T) {
	r := start(t, config(t), newClock())
	r.d.refused = 2
	req := &notifyv1alpha1.SendRequest{Destination: "ops", Template: "job", IdempotencyKey: "n"}
	for range 2 { // the repeat of the key says the same
		res, err := r.s.Send(as(me), connect.NewRequest(req))
		if err != nil || res.Msg.GetAccepted().GetRecipientsRefused() != 2 {
			t.Fatal(res, err)
		}
	}
	if !strings.Contains(r.log.String(), "recipients_refused=2") {
		t.Error(r.log)
	}
}
