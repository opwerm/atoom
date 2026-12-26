package openai_test

// The cases a driver that asks a model is held to, run here against the library: the gate and the client together, as a driver
// wires them, with the stand-in as the model's service. They were the cases of the conformance kit of the port `model` (record
// 0069) and move to the kits of the ports of the AI tasks (record 0071), where they go through a contract.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode"

	"connectrpc.com/connect"

	"atoom.id/common/refusal"
	"atoom.id/model"
	"atoom.id/model/modeltest"
	"atoom.id/model/openai"
)

const (
	instructions = "Say what you see, in one line."
	version      = "kit-1"
	token        = "kit-token-0123456789"
	callTimeout  = 10 * time.Second
)

// message is one message of a request after its first: bytes, or something else.
type message struct {
	b     []byte
	other bool
}

// messages is the rest of a request stream.
type messages struct {
	list []message
	read int
}

func (m *messages) Receive() bool {
	if m.read >= len(m.list) {
		return false
	}
	m.read++
	return true
}

func (m *messages) Chunk() ([]byte, bool) { return m.list[m.read-1].b, !m.list[m.read-1].other }
func (m *messages) Err() error            { return nil }

// driver is what a driver of a task does with the library.
type driver struct {
	client *openai.Client
	gate   *model.Gate
}

func newDriver(t *testing.T, o openai.Options) driver {
	t.Helper()
	c, err := openai.New(o)
	if err != nil {
		t.Fatal(err)
	}
	g, err := model.NewGate(c.GateConfig())
	if err != nil {
		t.Fatal(err)
	}
	return driver{client: c, gate: g}
}

func (d driver) do(ctx context.Context, task *model.Task, rest ...message) (*model.Result, error) {
	return model.Do(ctx, d.gate, task, &messages{list: rest}, d.client.Ask)
}

// question is a task and the bytes of its pictures.
type question struct {
	task *model.Task
	rest []message
}

func (q *question) text(s string) *question {
	q.task.Inputs = append(q.task.Inputs, model.Input{Text: s})
	return q
}

func (q *question) picture(mediaType string, data []byte) *question {
	q.task.Inputs = append(q.task.Inputs, model.Input{Picture: &model.PictureInput{Size: uint64(len(data)), MediaType: mediaType}})
	if len(data) > 0 {
		q.rest = append(q.rest, message{b: data})
	}
	return q
}

func tokenFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(p, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// kitLimits are small, so that the cases of the limits and of a stalled server take little time.
func kitLimits() *model.Limits {
	l := openai.DefaultLimits()
	l.TextBytes, l.Pictures, l.PictureBytes, l.PicturePixels = 64<<10, 4, 1<<20, 4<<20
	l.SendPixelsSide, l.AnswerBytes, l.WallMs = 512, 64<<10, 1500
	return l
}

var cases = []struct {
	name string
	run  func(*run)
}{
	{"info_is_set", info},
	{"an_answer_names_engine_build_usage_and_cost", answerFacts},
	{"an_answer_fits_its_schema", schemaAnswer},
	{"instructions_go_apart_from_the_material", apart},
	{"material_arrives_in_order", inOrder},
	{"pictures_leave_upright_and_without_metadata", metadata},
	{"pictures_are_shrunk_and_never_enlarged", shrinking},
	{"each_ending_has_its_outcome", endings},
	{"each_error_of_the_service_has_its_outcome", serviceErrors},
	{"no_redirect_is_followed", redirect},
	{"a_stalled_service_ends_in_slow", stall},
	{"a_caller_that_goes_away_closes_the_request", cancelled},
	{"a_call_while_every_place_is_taken_is_busy", busy},
	{"a_wrong_request_is_refused_and_nothing_is_sent", wrongRequests},
	{"a_wrong_schema_is_refused_and_nothing_is_sent", wrongSchemas},
	{"a_wider_reach_than_allowed_is_refused", reach},
	{"a_region_that_is_not_allowed_is_refused", regions},
	{"one_over_each_limit_is_refused", limits},
	{"a_picture_that_is_none_is_refused", badPictures},
	{"no_refusal_holds_a_word_of_the_input", noEcho},
	{"an_answer_holds_no_control_characters", controls},
	{"the_credential_is_sent", credential},
	{"a_good_question_works_after_all", func(r *run) { r.works("after every case") }},
}

type run struct {
	*testing.T
	d     driver
	info  openai.Info
	stand *modeltest.Server
	token string
}

// hold runs every case against one driver, one after another.
func hold(t *testing.T, d driver, stand *modeltest.Server, bearer string) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			c.run(&run{T: t, d: d, info: d.client.Info(), stand: stand, token: bearer})
		})
	}
	if m := stand.Malformed(); len(m) != 0 {
		t.Errorf("the stand-in could not read: %v", m)
	}
}

// The cases against a driver at home over loopback, over a Unix socket, on the network and hosted.
func TestCases(t *testing.T) {
	for name, c := range map[string]struct {
		reach   model.Reach
		regions []string
		unix    bool
		price   *model.Price
		token   bool
	}{
		"loopback": {reach: model.ReachMachine, token: true, price: &model.Price{Currency: "EUR", InputPerMillionMicros: 3, OutputPerMillionMicros: 5_000_000}},
		"unix":     {reach: model.ReachMachine, unix: true},
		"network":  {reach: model.ReachNetwork},
		"hosted":   {reach: model.ReachHosted, regions: []string{"eu-1", "eu-2"}, token: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			stand := modeltest.New()
			var address string
			var stop func()
			var err error
			if c.unix {
				sock := filepath.Join(shortDir(t), "s")
				l, lerr := net.Listen("unix", sock)
				if lerr != nil {
					t.Fatal(lerr)
				}
				address, stop = "unix:"+sock, stand.Serve(l)
			} else if address, stop, err = stand.Listen("127.0.0.1:0"); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(stop)
			var log strings.Builder
			o := openai.Options{
				Address: address, Model: "stand-model", ModelVersion: "v1", EngineVersion: "1", Service: "test", Reach: c.reach,
				Regions: c.regions, Limits: kitLimits(), Price: c.price, Logger: slog.New(slog.NewTextHandler(&syncWriter{b: &log}, nil)),
			}
			bearer := ""
			if c.token {
				o.TokenFile, bearer = tokenFile(t), token
			}
			hold(t, newDriver(t, o), stand, bearer)
			// Nothing of an input, of an answer or the token is in the log.
			for _, word := range []string{"atoomkitsecretword", "atoom-kit-secret-place", "[[standin", "red bicycle", token} {
				if strings.Contains(log.String(), word) {
					t.Errorf("the log holds %q", word)
				}
			}
			if !strings.Contains(log.String(), "outcome=ok") {
				t.Errorf("no line for a call")
			}
		})
	}
}

// A model that takes no pictures passes what applies to it.
func TestCasesTextOnly(t *testing.T) {
	stand := modeltest.New()
	address, stop, err := stand.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stop)
	o := options(address)
	o.TextOnly, o.Limits = true, kitLimits()
	hold(t, newDriver(t, o), stand, "")
}

// shortDir is a directory whose path is short enough for a Unix socket.
func shortDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("/tmp", "atoom-model-openai.")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	return d
}

// question starts a question the driver must take: the widest reach and a modest token limit.
func (r *run) question() *question {
	return &question{task: &model.Task{
		Instructions: instructions, Version: version, MaxOutputTokens: min(100, r.info.Limits.OutputTokens), AllowedReach: model.ReachHosted,
	}}
}

// marked is a question whose material holds one mark.
func (r *run) marked(b modeltest.Behaviour, content string) *question {
	return r.question().text(modeltest.Mark(b, content))
}

// outcome is one call and what the stand-in got of it.
type outcome struct {
	res  *model.Result
	err  error
	seen []*modeltest.Seen
}

func (r *run) send(q *question) outcome {
	before := r.stand.Count()
	ctx, cancel := context.WithTimeout(r.Context(), callTimeout)
	defer cancel()
	res, err := r.d.do(ctx, q.task, q.rest...)
	return outcome{res: res, err: err, seen: r.stand.Since(before)}
}

// answered holds a call to an answer after exactly one request.
func (r *run) answered(what string, c outcome) (*model.Result, *modeltest.Seen) {
	r.Helper()
	if c.err != nil {
		r.Fatalf("%s: %v", what, c.err)
	}
	if len(c.seen) != 1 {
		r.Fatalf("%s: %d requests to the service, want 1", what, len(c.seen))
	}
	return c.res, c.seen[0]
}

// codes are the codes a port gives the reasons. The cases state them themselves and take nothing from the library's table.
var codes = map[string]connect.Code{
	"bound": connect.CodeFailedPrecondition, "kind": connect.CodeFailedPrecondition, "broken": connect.CodeFailedPrecondition,
	"reach": connect.CodeFailedPrecondition, "cut": connect.CodeFailedPrecondition, "declined": connect.CodeFailedPrecondition,
	"unfit": connect.CodeAborted, "slow": connect.CodeDeadlineExceeded, "quota": connect.CodeResourceExhausted,
	"busy": connect.CodeResourceExhausted, "denied": connect.CodePermissionDenied, "engine": connect.CodeUnavailable, "killed": connect.CodeAborted,
	"schema": connect.CodeInvalidArgument,
}

// refused holds an error to the reason and its code.
func (r *run) refused(what string, err error, want string) {
	r.Helper()
	if err == nil {
		r.Errorf("%s: answered, want the refusal %s", what, want)
		return
	}
	got, _ := refusal.Reason(err)
	if got != want {
		r.Errorf("%s: %s with the reason %q, want the reason %s", what, connect.CodeOf(err), got, want)
		return
	}
	if code := codes[want]; connect.CodeOf(err) != code {
		r.Errorf("%s: reason %s with the code %s, want %s", what, got, connect.CodeOf(err), code)
	}
}

// unsent holds a call to a refusal with nothing sent and no attempt.
func (r *run) unsent(what string, c outcome, want string) {
	r.Helper()
	r.refused(what, c.err, want)
	if len(c.seen) != 0 {
		r.Errorf("%s: %d requests to the service, want none", what, len(c.seen))
	}
	if _, ok := model.AttemptOf(c.err); ok {
		r.Errorf("%s: an attempt, though nothing was sent", what)
	}
}

// sent holds a call to a refusal after exactly one request, with an attempt that names the engine and the build.
func (r *run) sent(what string, c outcome, want string) *model.Attempt {
	r.Helper()
	r.refused(what, c.err, want)
	if len(c.seen) != 1 {
		r.Errorf("%s: %d requests to the service, want 1", what, len(c.seen))
	}
	a, ok := model.AttemptOf(c.err)
	if !ok {
		r.Errorf("%s: no attempt, though the request was sent", what)
		return nil
	}
	if a.Build != r.info.Build || a.Engine.Model != r.info.Engine.Model || a.Engine.Instructions != version {
		r.Errorf("%s: the attempt names the engine %+v and the build %q", what, a.Engine, a.Build)
	}
	return a
}

// works holds the driver to answering a good question. A call that was given up keeps its place until the driver saw that its
// caller is gone, so the question is asked again for a while as long as the answer is busy.
func (r *run) works(after string) {
	r.Helper()
	c := r.send(r.marked(modeltest.OK, "still here"))
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); c = r.send(r.marked(modeltest.OK, "still here")) {
		if _, reason := model.Classify(c.err); reason != "busy" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	switch {
	case c.err != nil:
		r.Fatalf("a good question %s: %v", after, c.err)
	case c.res.Text != "still here":
		r.Fatalf("a good question %s: the answer %q", after, c.res.Text)
	}
}

func info(r *run) {
	e, l, d := r.info.Engine, r.info.Limits, r.info.Data
	if e.Name == "" || e.Version == "" || e.Model == "" || e.Service == "" || !e.Generated || e.Instructions != "" {
		r.Errorf("the engine %+v", e)
	}
	if l.TextBytes == 0 || l.OutputTokens == 0 || l.WallMs == 0 || l.Concurrency == 0 {
		r.Errorf("text_bytes, output_tokens, wall_ms and concurrency are limits of every driver: %+v", l)
	}
	if l.AnswerBytes == 0 || l.AnswerBytes > model.MaxAnswerBytes {
		r.Errorf("answer_bytes %d, want 1 to %d", l.AnswerBytes, model.MaxAnswerBytes)
	}
	for _, t := range r.info.PictureTypes {
		if t != "image/jpeg" && t != "image/png" {
			r.Errorf("a picture type %q that is not known", t)
		}
	}
	if len(r.info.PictureTypes) > 0 && (l.Pictures == 0 || l.PictureBytes == 0 || l.PicturePixels == 0 || l.SendPixelsSide == 0) {
		r.Errorf("a driver that takes pictures has their limits: %+v", l)
	}
	if r.info.Build == "" {
		r.Errorf("no build")
	}
	if d.Reach < model.ReachMachine || d.Reach > model.ReachHosted || d.Destination == "" {
		r.Errorf("the data flow %+v", d)
	}
	if strings.ContainsAny(d.Destination, "@?/#") {
		r.Errorf("the destination %q holds a credential, a path or a query", d.Destination)
	}
	if p := r.info.Price; p != nil && p.Currency == "" {
		r.Errorf("a price with no currency")
	}
}

// usage is what an answer must count for these tokens.
func (r *run) usage(in, out uint64) model.Usage {
	u := model.Usage{InputTokens: &in, OutputTokens: &out}
	model.SetCost(&u, r.info.Price)
	return u
}

func answerFacts(r *run) {
	res, _ := r.answered("a plain question", r.send(r.marked(modeltest.OK, "a red bicycle\nby a wall")))
	if res.Text != "a red bicycle\nby a wall" || res.Cut {
		r.Errorf("the text %q, cut %v", res.Text, res.Cut)
	}
	want := r.info.Engine
	want.Instructions = version
	if res.Engine != want {
		r.Errorf("the engine %+v, want %+v", res.Engine, want)
	}
	if res.Build != r.info.Build {
		r.Errorf("the build %q, Info names %q", res.Build, r.info.Build)
	}
	if w := r.usage(modeltest.InputTokens, modeltest.OutputTokens); !reflect.DeepEqual(res.Usage, w) {
		r.Errorf("the usage %+v, want %+v", res.Usage, w)
	}
	if len(res.Shrunk) != 0 {
		r.Errorf("shrunk %v with no picture", res.Shrunk)
	}
	res, _ = r.answered("a question the model thought about", r.send(r.marked(modeltest.Reasoned, "yes")))
	if n := res.Usage.ReasoningTokens; n == nil || *n != modeltest.ReasoningTokens {
		r.Errorf("reasoning tokens %v, want %d", n, modeltest.ReasoningTokens)
	}
	res, _ = r.answered("a service that counts nothing", r.send(r.marked(modeltest.NoUsage, "yes")))
	if u := res.Usage; u.InputTokens != nil || u.OutputTokens != nil || u.CostMicros != nil {
		r.Errorf("usage %+v where the service counted nothing: not known is not zero", u)
	}
}

const kitSchema = `{"type":"object","additionalProperties":false,"required":["title","total","kind"],` +
	`"properties":{"title":{"type":"string","description":"the title"},"total":{"type":["number","null"]},"kind":{"enum":["invoice","photo"]}}}`

func (r *run) withSchema(b modeltest.Behaviour, content string) *question {
	q := r.marked(b, content)
	q.task.Schema = kitSchema
	return q
}

func schemaAnswer(r *run) {
	res, seen := r.answered("a question with a schema", r.send(r.withSchema(modeltest.OK, ` { "title": "x", "total": null, "kind": "photo" } `)))
	if res.Text != `{"title":"x","total":null,"kind":"photo"}` || res.Cut {
		r.Errorf("the text %q, cut %v", res.Text, res.Cut)
	}
	if seen.Schema != kitSchema {
		r.Errorf("the service got the schema %s", seen.Schema)
	}
}

func apart(r *run) {
	q := r.marked(modeltest.OK, "ok")
	q.task.MaxOutputTokens = min(77, r.info.Limits.OutputTokens)
	_, seen := r.answered("a question", r.send(q))
	if len(seen.System) != 1 || seen.System[0] != instructions {
		r.Errorf("the system messages %q, want the instructions alone", seen.System)
	}
	for _, p := range seen.Parts {
		if strings.Contains(p.Text, instructions) {
			r.Errorf("the instructions are among the material")
		}
	}
	if seen.Tools {
		r.Errorf("the request offers tools")
	}
	if seen.MaxTokens != uint64(q.task.MaxOutputTokens) {
		r.Errorf("the token limit %d, want %d", seen.MaxTokens, q.task.MaxOutputTokens)
	}
}

func (r *run) pictures() {
	if len(r.info.PictureTypes) == 0 {
		r.Skip("the driver takes no pictures")
	}
}

func inOrder(r *run) {
	r.pictures()
	first, second := modeltest.Mark(modeltest.OK, "ok"), "the second text"
	q := r.question().text(first).picture("image/png", pngPicture(30, 10, "a")).text(second).picture("image/jpeg", jpegPicture(12, 34, 1, "b"))
	_, seen := r.answered("texts and pictures", r.send(q))
	if len(seen.Parts) != 4 {
		r.Fatalf("%d parts of material, want 4", len(seen.Parts))
	}
	if seen.Parts[0].Text != first || seen.Parts[2].Text != second {
		r.Errorf("the texts are not where they were")
	}
	if kind, w, h := size(seen.Parts[1].Data); kind != "image/png" || seen.Parts[1].MediaType != kind || w != 30 || h != 10 {
		r.Errorf("the second part is %s of %d by %d, want the PNG of 30 by 10", kind, w, h)
	}
	if kind, w, h := size(seen.Parts[3].Data); kind != "image/jpeg" || seen.Parts[3].MediaType != kind || w != 12 || h != 34 {
		r.Errorf("the fourth part is %s of %d by %d, want the JPEG of 12 by 34", kind, w, h)
	}
}

func metadata(r *run) {
	r.pictures()
	const word = "atoom-kit-secret-place"
	for _, p := range []struct {
		kind string
		data []byte
		w, h int // upright
	}{
		{"image/jpeg", jpegPicture(40, 20, 6, word), 20, 40},
		{"image/png", pngPicture(40, 20, word), 40, 20},
	} {
		res, seen := r.answered("a picture with metadata", r.send(r.marked(modeltest.OK, "ok").picture(p.kind, p.data)))
		for _, part := range seen.Parts {
			if part.Data == nil {
				continue
			}
			for _, leak := range []string{word, "Exif", "tEXt", "eXIf"} {
				if bytes.Contains(part.Data, []byte(leak)) {
					r.Errorf("%s: the picture that was sent holds %q", p.kind, leak)
				}
			}
			if _, w, h := size(part.Data); w != p.w || h != p.h {
				r.Errorf("%s: sent as %d by %d, want it upright, %d by %d", p.kind, w, h, p.w, p.h)
			}
		}
		if len(res.Shrunk) != 0 {
			r.Errorf("%s: a small picture is named as shrunk: %v", p.kind, res.Shrunk)
		}
	}
}

func shrinking(r *run) {
	r.pictures()
	limit := int(r.info.Limits.SendPixelsSide)
	check := func(what string, side uint32, w, h, sentW int) {
		sentH := max(1, (h*sentW+w/2)/w)
		q := r.marked(modeltest.OK, "ok").picture("image/png", pngPicture(w, h, "c"))
		q.task.PictureSide = side
		res, seen := r.answered(what, r.send(q))
		var got []byte
		for _, p := range seen.Parts {
			if p.Data != nil {
				got = p.Data
			}
		}
		if _, gw, gh := size(got); gw != sentW || gh != sentH {
			r.Errorf("%s: sent as %d by %d, want %d by %d", what, gw, gh, sentW, sentH)
		}
		var want []model.Shrunk
		if sentW != w {
			want = []model.Shrunk{{Input: 1, Width: uint32(w), Height: uint32(h), SentWidth: uint32(sentW), SentHeight: uint32(sentH)}} //nolint:gosec // small
		}
		if !slices.Equal(res.Shrunk, want) {
			r.Errorf("%s: shrunk %v, want %v", what, res.Shrunk, want)
		}
	}
	over := limit + 64
	check("a task's side below the driver's", uint32(limit/2), limit, 16, limit/2) //nolint:gosec // a limit
	check("a task's side above the driver's", uint32(limit*4), over, 16, limit)    //nolint:gosec // a limit
	check("no side of the task", 0, over, 16, limit)
	check("a picture smaller than the side", uint32(limit), 40, 16, 40) //nolint:gosec // a limit
}

func endings(r *run) {
	res, _ := r.answered("free text cut by the token limit", r.send(r.marked(modeltest.Cut, "half a sen")))
	if !res.Cut || res.Text != "half a sen" {
		r.Errorf("a cut free text: %q, cut %v", res.Text, res.Cut)
	}
	for _, c := range []struct {
		what    string
		b       modeltest.Behaviour
		content string
		schema  bool
		want    string
	}{
		{"cut with thinking and no text", modeltest.CutThinking, "", false, "cut"},
		{"a cut answer with a schema", modeltest.Cut, `{"title":"x","total":1,"kind":"photo"}`, true, "cut"},
		{"a filter", modeltest.Filtered, "", false, "declined"},
		{"a refusal of the model", modeltest.Refused, "", false, "declined"},
		{"an unknown way to end", modeltest.UnknownStop, "text", false, "killed"},
		{"no text at all", modeltest.OK, " \n ", false, "unfit"},
		{"half a JSON value", modeltest.OK, `{"title":"x","total":`, true, "unfit"},
		{"two JSON values", modeltest.OK, `{"title":"x","total":1,"kind":"photo"}{}`, true, "unfit"},
		{"a property missing", modeltest.OK, `{"title":"x","total":1}`, true, "unfit"},
		{"a property too many", modeltest.OK, `{"title":"x","total":1,"kind":"photo","more":1}`, true, "unfit"},
		{"a property named twice", modeltest.OK, `{"title":"x","title":"y","total":1,"kind":"photo"}`, true, "unfit"},
		{"another type", modeltest.OK, `{"title":"x","total":"1","kind":"photo"}`, true, "unfit"},
		{"a value outside the enum", modeltest.OK, `{"title":"x","total":1,"kind":"cat"}`, true, "unfit"},
		{"words around the value", modeltest.OK, "```json\n{}\n```", true, "unfit"},
	} {
		q := r.marked(c.b, c.content)
		if c.schema {
			q = r.withSchema(c.b, c.content)
		}
		a := r.sent(c.what, r.send(q), c.want)
		if a != nil && (a.Usage.OutputTokens == nil || *a.Usage.OutputTokens != modeltest.OutputTokens) {
			r.Errorf("%s: the attempt counts %+v", c.what, a.Usage)
		}
	}
}

func serviceErrors(r *run) {
	for _, c := range []struct {
		b    modeltest.Behaviour
		want string
		none bool // no model ran: the tokens are zero
	}{
		{modeltest.Busy, "quota", true},
		{modeltest.BusyRetry, "quota", true},
		{modeltest.NoKey, "denied", true},
		{modeltest.Forbidden, "denied", true},
		{modeltest.NoModel, "denied", true},
		{modeltest.TooLong, "bound", true},
		{modeltest.TooLongNamed, "bound", true},
		{modeltest.TooLarge, "bound", true},
		{modeltest.Broken, "killed", false},
		{modeltest.Rejected, "killed", false},
		{modeltest.Loading, "engine", false},
		{modeltest.BadGateway, "engine", false},
		{modeltest.NoAnswer, "engine", false},
		{modeltest.Garbage, "killed", false},
		{modeltest.Dies, "killed", false},
		{modeltest.BrokenOff, "killed", false},
	} {
		a := r.sent(string(c.b), r.send(r.marked(c.b, "")), c.want)
		if a == nil {
			continue
		}
		u := a.Usage
		if c.none && (u.InputTokens == nil || u.OutputTokens == nil || *u.InputTokens != 0 || *u.OutputTokens != 0) {
			r.Errorf("%s: no model ran, and the attempt counts %+v", c.b, u)
		}
		if !c.none && (u.InputTokens != nil || u.OutputTokens != nil) {
			r.Errorf("%s: nothing was counted, not known is not zero, and the attempt says %+v", c.b, u)
		}
		var after time.Duration
		if c.b == modeltest.BusyRetry {
			after = modeltest.RetryAfterSeconds * time.Second
		}
		if a.RetryAfter != after {
			r.Errorf("%s: retry after %s, want %s", c.b, a.RetryAfter, after)
		}
	}
	r.works("after the errors of the service")
}

func redirect(r *run) {
	before := r.stand.Redirected()
	r.sent("a redirect", r.send(r.marked(modeltest.Redirect, "")), "killed")
	if n := r.stand.Redirected() - before; n != 0 {
		r.Errorf("the redirect was followed %d times", n)
	}
}

func (r *run) wall() time.Duration {
	return time.Duration(r.info.Limits.WallMs) * time.Millisecond //nolint:gosec // a limit
}

func stall(r *run) {
	start := time.Now()
	r.sent("a service that never answers", r.send(r.marked(modeltest.Stall, "")), "slow")
	if took := time.Since(start); took > r.wall()+5*time.Second {
		r.Errorf("it took %s with a wall of %s", took, r.wall())
	}
	r.works("after a stall")
}

// held starts a call that the service never answers, waits until the service has it, and returns the request and the function that
// gives the call up and waits for it.
func (r *run) held() (*modeltest.Seen, func()) {
	before := r.stand.Count()
	ctx, cancel := context.WithCancel(r.Context())
	done := make(chan error, 1)
	q := r.marked(modeltest.Stall, "")
	go func() {
		_, err := r.d.do(ctx, q.task, q.rest...)
		done <- err
	}()
	end := time.Now().Add(10 * time.Second)
	for r.stand.Count() == before {
		if time.Now().After(end) {
			cancel()
			r.Fatalf("the request did not reach the service: %v", <-done)
		}
		time.Sleep(2 * time.Millisecond)
	}
	return r.stand.Since(before)[0], func() {
		cancel()
		// A call that was given up fails; a success would mean the service was not held.
		if err := <-done; err == nil {
			r.Error("a call that was given up succeeded")
		}
	}
}

func cancelled(r *run) {
	seen, giveUp := r.held()
	giveUp()
	start := time.Now()
	select {
	case <-seen.Closed():
		if time.Since(start) >= r.wall()-500*time.Millisecond {
			r.Errorf("the request was closed by the wall time, not by the caller going away")
		}
	case <-time.After(r.wall() / 2):
		r.Errorf("the caller went away and the request to the service stays open")
	}
	r.works("after a caller that went away")
}

func busy(r *run) {
	var release []func()
	defer func() {
		for _, f := range release {
			f()
		}
	}()
	for range r.info.Limits.Concurrency {
		_, giveUp := r.held()
		release = append(release, giveUp)
	}
	r.unsent("a call while every place is taken", r.send(r.marked(modeltest.OK, "")), "busy")
	for _, f := range release {
		f()
	}
	release = nil
	r.works("after the places are free")
}

func wrongRequests(r *run) {
	good := r.marked(modeltest.OK, "").task
	change := func(f func(*model.Task)) *question {
		t := *good
		t.Inputs = slices.Clone(good.Inputs)
		f(&t)
		return &question{task: &t}
	}
	r.unsent("no task", r.send(&question{}), "schema")
	r.unsent("a second message that is no chunk", r.send(&question{task: good, rest: []message{{other: true}}}), "schema")
	r.unsent("a chunk with no picture", r.send(&question{task: good, rest: []message{{b: []byte("x")}}}), "schema")
	for what, f := range map[string]func(*model.Task){
		"no version":                func(t *model.Task) { t.Version = "" },
		"a version of two lines":    func(t *model.Task) { t.Version = "a\nb" },
		"no input":                  func(t *model.Task) { t.Inputs = nil },
		"an input with nothing":     func(t *model.Task) { t.Inputs = append(t.Inputs, model.Input{}) },
		"a text that is a picture":  func(t *model.Task) { t.Inputs[0].Picture = &model.PictureInput{Size: 1, MediaType: "image/png"} },
		"no token limit":            func(t *model.Task) { t.MaxOutputTokens = 0 },
		"no reach":                  func(t *model.Task) { t.AllowedReach = 0 },
		"a reach that is not known": func(t *model.Task) { t.AllowedReach = 9 },
	} {
		r.unsent(what, r.send(change(f)), "schema")
	}
	if len(r.info.PictureTypes) > 0 {
		data := pngPicture(8, 8, "d")
		with := func(rest ...[]byte) *question {
			q := change(func(t *model.Task) {
				t.Inputs = append(t.Inputs, model.Input{Picture: &model.PictureInput{Size: uint64(len(data)), MediaType: "image/png"}})
			})
			for _, b := range rest {
				q.rest = append(q.rest, message{b: b})
			}
			return q
		}
		r.unsent("fewer bytes than the size", r.send(with(data[:len(data)-1])), "schema")
		r.unsent("more bytes than the size", r.send(with(data, []byte("x"))), "schema")
		r.unsent("a picture with no bytes", r.send(with()), "schema")
		r.answered("a picture in three chunks", r.send(with(data[:7], nil, data[7:])))
	}
}

func wrongSchemas(r *run) {
	nullable := make([]string, model.MaxNullable+1)
	names := make([]string, len(nullable))
	for i := range nullable {
		names[i] = `"p` + strconv.Itoa(i) + `"`
		nullable[i] = names[i] + `:{"type":["string","null"]}`
	}
	for what, s := range map[string]string{
		"not JSON":                  `{`,
		"not an object":             `[]`,
		"no type":                   `{}`,
		"a reference":               `{"$ref":"#/x"}`,
		"a pattern":                 `{"type":"string","pattern":"a"}`,
		"a length":                  `{"type":"string","maxLength":1}`,
		"an open object":            `{"type":"object","properties":{},"required":[]}`,
		"a property not required":   `{"type":"object","additionalProperties":false,"properties":{"a":{"type":"string"}},"required":[]}`,
		"a union of two types":      `{"type":["string","number"]}`,
		"an array with no items":    `{"type":"array"}`,
		"a keyword named twice":     `{"type":"string","type":"number"}`,
		"too many nullable members": `{"type":"object","additionalProperties":false,"required":[` + strings.Join(names, ",") + `],"properties":{` + strings.Join(nullable, ",") + `}}`,
	} {
		q := r.marked(modeltest.OK, "")
		q.task.Schema = s
		r.unsent("a schema with "+what, r.send(q), "schema")
	}
}

func reach(r *run) {
	have := r.info.Data.Reach
	q := r.marked(modeltest.OK, "")
	q.task.AllowedReach = have
	r.answered("a call that allows the driver's reach", r.send(q))
	if have == model.ReachMachine {
		return // the narrowest reach: no call can allow less
	}
	q = r.marked(modeltest.OK, "")
	q.task.AllowedReach = have - 1
	if len(r.info.PictureTypes) > 0 {
		q.picture("image/png", pngPicture(8, 8, "e"))
	}
	r.unsent("a call that allows less than the driver's reach", r.send(q), "reach")
}

func regions(r *run) {
	d := r.info.Data
	q := r.marked(modeltest.OK, "")
	q.task.AllowedRegions = []string{"atoom-kit-nowhere"}
	if d.Reach != model.ReachHosted {
		r.answered("a list of regions to a driver that is not hosted", r.send(q))
		return
	}
	r.unsent("regions that are not the driver's", r.send(q), "reach")
	q = r.marked(modeltest.OK, "")
	q.task.AllowedRegions = append(slices.Clone(d.Regions), "atoom-kit-nowhere")
	r.answered("every region of the driver and one more", r.send(q))
	q = r.marked(modeltest.OK, "")
	q.task.AllowedRegions = append([]string{"atoom-kit-nowhere"}, d.Regions[1:]...)
	r.unsent("one region of the driver missing", r.send(q), "reach")
}

func limits(r *run) {
	l := r.info.Limits
	q := r.marked(modeltest.OK, "")
	q.task.MaxOutputTokens = l.OutputTokens + 1
	r.unsent("a token more than output_tokens", r.send(q), "bound")

	q = r.marked(modeltest.OK, "")
	have := len(q.task.Instructions) + len(q.task.Inputs[0].Text)
	q.text(strings.Repeat("a", int(l.TextBytes)-have+1)) //nolint:gosec // a small limit
	r.unsent("a byte more than text_bytes", r.send(q), "bound")

	r.sent("an answer over answer_bytes", r.send(r.marked(modeltest.RepeatLetter, strconv.FormatUint(l.AnswerBytes+1, 10))), "bound")

	// More than any answer of answer_bytes can take, however it is escaped, with room for the rest of the response: the client
	// stops reading. What follows the space is a good answer, so a client that reads it all gives it.
	size := 6*l.AnswerBytes + 9<<20
	r.sent("a response far over answer_bytes", r.send(r.marked(modeltest.Oversized, strconv.FormatUint(size, 10))), "killed")

	if len(r.info.PictureTypes) == 0 {
		return
	}
	q = r.marked(modeltest.OK, "")
	for range l.Pictures + 1 {
		q.picture("image/png", pngPicture(4, 4, "f"))
	}
	r.unsent("a picture more than pictures", r.send(q), "bound")
	q = r.marked(modeltest.OK, "")
	q.task.Inputs = append(q.task.Inputs, model.Input{Picture: &model.PictureInput{Size: l.PictureBytes + 1, MediaType: "image/png"}})
	r.unsent("a byte more than picture_bytes", r.send(q), "bound")
	r.unsent("a picture that claims huge dimensions", r.send(r.marked(modeltest.OK, "").picture("image/png", hugePNG())), "bound")
}

func badPictures(r *run) {
	r.pictures()
	good := pngPicture(16, 16, "g")
	for _, c := range []struct {
		what, kind string
		data       []byte
		want       string
	}{
		{"a media type that is not taken", "image/gif", good, "kind"},
		{"bytes of another kind", "image/png", []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;"), "kind"},
		{"a picture cut short", "image/png", good[:45], "broken"},
		{"a JPEG with nothing in it", "image/jpeg", []byte{0xff, 0xd8, 0xff, 0xd9}, "broken"},
		{"an empty picture", "image/png", nil, "kind"},
	} {
		r.unsent(c.what, r.send(r.marked(modeltest.OK, "").picture(c.kind, c.data)), c.want)
	}
}

// holds says whether the text of an error, of a detail of it or of its attempt holds word.
func holds(err error, word string) bool {
	if err == nil {
		return false
	}
	if strings.Contains(err.Error(), word) {
		return true
	}
	if a, ok := model.AttemptOf(err); ok && strings.Contains(fmt.Sprintf("%+v", *a), word) {
		return true
	}
	var cerr *connect.Error
	if errors.As(err, &cerr) {
		for _, d := range cerr.Details() {
			if v, derr := d.Value(); derr == nil && strings.Contains(fmt.Sprint(v), word) {
				return true
			}
		}
		for _, h := range cerr.Meta() {
			if strings.Contains(strings.Join(h, " "), word) {
				return true
			}
		}
	}
	return false
}

func noEcho(r *run) {
	const word = "atoomkitsecretword"
	for _, b := range []modeltest.Behaviour{
		modeltest.Cut, modeltest.CutThinking, modeltest.Filtered, modeltest.Refused, modeltest.UnknownStop, modeltest.Busy,
		modeltest.NoKey, modeltest.Forbidden, modeltest.NoModel, modeltest.TooLong, modeltest.TooLongNamed, modeltest.TooLarge,
		modeltest.Broken, modeltest.Loading, modeltest.Garbage,
	} {
		q := r.question()
		q.task.Instructions = "instructions " + word
		q.text(word + " " + modeltest.Mark(b, `"`+word))
		q.task.Schema = `{"type":"string","description":"` + word + `"}`
		if c := r.send(q); holds(c.err, word) {
			r.Errorf("%s: the refusal holds a word of the input or of the answer", b)
		}
	}
	q := r.question().text("x")
	q.task.Schema = `{"` + word + `":1}`
	if c := r.send(q); holds(c.err, word) {
		r.Errorf("the refusal of a schema holds a word of it")
	}
}

func dirty(s string) bool {
	return strings.ContainsFunc(s, func(c rune) bool {
		return c != '\n' && c != '\t' && (unicode.IsControl(c) || c >= '\u202a' && c <= '\u202e' || c >= '\u2066' && c <= '\u2069' || c >= 0xe0000 && c <= 0xe007f)
	})
}

func controls(r *run) {
	res, _ := r.answered("an answer with control characters", r.send(r.marked(modeltest.OK, "a\x00b\x1b[31mc\u202ed\r\ne\tf\u2067g\U000e0001h\U000e007f \u200e\u200f\u061c")))
	if dirty(res.Text) || !strings.HasPrefix(res.Text, "ab") {
		r.Errorf("the text %q", res.Text)
	}
	if !strings.HasSuffix(res.Text, "gh \u200e\u200f\u061c") {
		r.Errorf("the direction marks are gone: %q", res.Text)
	}
	q := r.marked(modeltest.OK, `{"a\u202eb":"c\u0000d\u202ee"}`)
	q.task.Schema = `{"type":"object","additionalProperties":false,"required":["ab"],"properties":{"ab":{"type":"string"}}}`
	res, _ = r.answered("a JSON answer that hides control characters in escapes", r.send(q))
	if res.Text != `{"ab":"cde"}` {
		r.Errorf("the text %q", res.Text)
	}
}

func credential(r *run) {
	_, seen := r.answered("a question", r.send(r.marked(modeltest.OK, "")))
	want := ""
	if r.token != "" {
		want = "Bearer " + r.token
	}
	if seen.Authorization != want {
		r.Errorf("the Authorization header is not the one the client was given")
	}
}
