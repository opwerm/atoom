package conformance

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"atoom.id/model"
	"atoom.id/model/conformance/standin"
	modelv1alpha1 "atoom.id/model/gen/atoom/model/v1alpha1"
)

var cases = []testCase{
	{"capabilities_are_set_and_the_same_twice", capabilities},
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

func capabilities(r *run) {
	c := r.caps
	e, l, d := c.GetEngine(), c.GetLimits(), c.GetData()
	if e.GetName() == "" || e.GetVersion() == "" || e.GetModel() == "" || e.GetService() == "" || !e.GetGenerated() || e.GetInstructions() != "" {
		r.errorf("the engine %v", e)
	}
	if l.GetTextBytes() == 0 || l.GetOutputTokens() == 0 || l.GetWallMs() == 0 || l.GetConcurrency() == 0 {
		r.errorf("text_bytes, output_tokens, wall_ms and concurrency are limits of every driver: %v", l)
	}
	if l.GetAnswerBytes() == 0 || l.GetAnswerBytes() > model.MaxAnswerBytes {
		r.errorf("answer_bytes %d, want 1 to %d", l.GetAnswerBytes(), model.MaxAnswerBytes)
	}
	for _, t := range c.GetPictureTypes() {
		if t != "image/jpeg" && t != "image/png" {
			r.errorf("a picture type %q that the port does not know", t)
		}
	}
	if len(c.GetPictureTypes()) > 0 && (l.GetPictures() == 0 || l.GetPictureBytes() == 0 || l.GetPicturePixels() == 0 || l.GetSendPixelsSide() == 0) {
		r.errorf("a driver that takes pictures has their limits: %v", l)
	}
	if c.GetBuild() == "" {
		r.errorf("no build")
	}
	if d.GetReach() < modelv1alpha1.Reach_REACH_MACHINE || d.GetReach() > modelv1alpha1.Reach_REACH_HOSTED || d.GetDestination() == "" {
		r.errorf("the data flow %v", d)
	}
	if strings.ContainsAny(d.GetDestination(), "@?/#") {
		r.errorf("the destination %q holds a credential, a path or a query", d.GetDestination())
	}
	if p := c.GetPrice(); p != nil && p.GetCurrency() == "" {
		r.errorf("a price with no currency")
	}
	ctx, cancel := context.WithTimeout(r.ctx, r.o.CallTimeout)
	defer cancel()
	again, err := r.c.Capabilities(ctx, connect.NewRequest(&modelv1alpha1.CapabilitiesRequest{}))
	if err != nil {
		r.fatalf("Capabilities: %w", err)
	}
	if !proto.Equal(again.Msg, c) {
		r.errorf("Capabilities answered %v and then %v", c, again.Msg)
	}
}

// usage is what an answer must count for these tokens.
func (r *run) usage(in, out uint64) *modelv1alpha1.Usage {
	u := &modelv1alpha1.Usage{InputTokens: &in, OutputTokens: &out}
	model.SetCost(u, r.caps.GetPrice())
	return u
}

func answerFacts(r *run) {
	res, _ := r.answered("a plain question", r.send(r.marked(standin.OK, "a red bicycle\nby a wall")))
	if res.GetText() != "a red bicycle\nby a wall" || res.GetCut() {
		r.errorf("the text %q, cut %v", res.GetText(), res.GetCut())
	}
	want := proto.CloneOf(r.caps.GetEngine())
	want.Instructions = version
	if !proto.Equal(res.GetEngine(), want) {
		r.errorf("the engine %v, want %v", res.GetEngine(), want)
	}
	if res.GetBuild() != r.caps.GetBuild() {
		r.errorf("the build %q, Capabilities names %q", res.GetBuild(), r.caps.GetBuild())
	}
	if w := r.usage(standin.InputTokens, standin.OutputTokens); !proto.Equal(res.GetUsage(), w) {
		r.errorf("the usage %v, want %v", res.GetUsage(), w)
	}
	if len(res.GetShrunk()) != 0 {
		r.errorf("shrunk %v with no picture", res.GetShrunk())
	}
	res, _ = r.answered("a question the model thought about", r.send(r.marked(standin.Reasoned, "yes")))
	if res.GetUsage().GetReasoningTokens() != standin.ReasoningTokens {
		r.errorf("reasoning tokens %d, want %d", res.GetUsage().GetReasoningTokens(), standin.ReasoningTokens)
	}
	res, _ = r.answered("a service that counts nothing", r.send(r.marked(standin.NoUsage, "yes")))
	if u := res.GetUsage(); u.GetInputTokens() != 0 || u.InputTokens != nil || u.OutputTokens != nil || u.CostMicros != nil {
		r.errorf("usage %v where the service counted nothing: not known is not zero", u)
	}
}

const kitSchema = `{"type":"object","additionalProperties":false,"required":["title","total","kind"],` +
	`"properties":{"title":{"type":"string","description":"the title"},"total":{"type":["number","null"]},"kind":{"enum":["invoice","photo"]}}}`

func (r *run) withSchema(b standin.Behaviour, content string) *model.Request {
	q := r.marked(b, content)
	q.Task.AnswerSchema = kitSchema
	return q
}

func schemaAnswer(r *run) {
	if !r.caps.GetAnswerSchema() {
		q := r.withSchema(standin.OK, "")
		r.unsent("a schema to a driver that takes none", r.send(q), "schema")
		return
	}
	res, seen := r.answered("a question with a schema", r.send(r.withSchema(standin.OK, ` { "title": "x", "total": null, "kind": "photo" } `)))
	if res.GetText() != `{"title":"x","total":null,"kind":"photo"}` || res.GetCut() {
		r.errorf("the text %q, cut %v", res.GetText(), res.GetCut())
	}
	if seen.Schema != kitSchema {
		r.errorf("the service got the schema %s", seen.Schema)
	}
}

func apart(r *run) {
	q := r.marked(standin.OK, "ok")
	q.Task.MaxOutputTokens = min(77, r.caps.GetLimits().GetOutputTokens())
	_, seen := r.answered("a question", r.send(q))
	if len(seen.System) != 1 || seen.System[0] != instructions {
		r.errorf("the system messages %q, want the instructions alone", seen.System)
	}
	for _, p := range seen.Parts {
		if strings.Contains(p.Text, instructions) {
			r.errorf("the instructions are among the material")
		}
	}
	if seen.Tools {
		r.errorf("the request offers tools")
	}
	if seen.MaxTokens != uint64(q.Task.GetMaxOutputTokens()) {
		r.errorf("the token limit %d, want %d", seen.MaxTokens, q.Task.GetMaxOutputTokens())
	}
}

func (r *run) pictures() {
	if len(r.caps.GetPictureTypes()) == 0 {
		r.skip("the driver takes no pictures")
	}
}

func addPicture(q *model.Request, mediaType string, data []byte) *model.Request {
	return q.Picture(mediaType, uint64(len(data)), bytes.NewReader(data))
}

func inOrder(r *run) {
	r.pictures()
	first, second := standin.Mark(standin.OK, "ok"), "the second text"
	q := r.request().Text(first)
	addPicture(q, "image/png", pngPicture(30, 10, "a"))
	q.Text(second)
	pictures := 1
	if r.caps.GetLimits().GetPictures() > 1 {
		addPicture(q, "image/jpeg", jpegPicture(12, 34, 1, "b"))
		pictures = 2
	}
	_, seen := r.answered("texts and pictures", r.send(q))
	if len(seen.Parts) != 2+pictures {
		r.fatalf("%d parts of material, want %d", len(seen.Parts), 2+pictures)
	}
	if seen.Parts[0].Text != first || seen.Parts[2].Text != second {
		r.errorf("the texts are not where they were")
	}
	if kind, w, h := size(seen.Parts[1].Data); kind != "image/png" || seen.Parts[1].MediaType != kind || w != 30 || h != 10 {
		r.errorf("the second part is %s of %d by %d, want the PNG of 30 by 10", kind, w, h)
	}
	if pictures == 2 {
		if kind, w, h := size(seen.Parts[3].Data); kind != "image/jpeg" || seen.Parts[3].MediaType != kind || w != 12 || h != 34 {
			r.errorf("the fourth part is %s of %d by %d, want the JPEG of 12 by 34", kind, w, h)
		}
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
		res, seen := r.answered("a picture with metadata", r.send(addPicture(r.marked(standin.OK, "ok"), p.kind, p.data)))
		for _, part := range seen.Parts {
			if part.Data == nil {
				continue
			}
			for _, leak := range []string{word, "Exif", "tEXt", "eXIf"} {
				if bytes.Contains(part.Data, []byte(leak)) {
					r.errorf("%s: the picture that was sent holds %q", p.kind, leak)
				}
			}
			if _, w, h := size(part.Data); w != p.w || h != p.h {
				r.errorf("%s: sent as %d by %d, want it upright, %d by %d", p.kind, w, h, p.w, p.h)
			}
		}
		if len(res.GetShrunk()) != 0 {
			r.errorf("%s: a small picture is named as shrunk: %v", p.kind, res.GetShrunk())
		}
	}
}

func shrinking(r *run) {
	r.pictures()
	limit := int(r.caps.GetLimits().GetSendPixelsSide())
	if limit < 64 || limit > 8192 {
		r.skip("send_pixels_side is not between 64 and 8192")
	}
	check := func(what string, side uint32, w, h, sentW int) {
		sentH := max(1, (h*sentW+w/2)/w)
		q := addPicture(r.marked(standin.OK, "ok"), "image/png", pngPicture(w, h, "c"))
		q.Task.PictureSide = side
		res, seen := r.answered(what, r.send(q))
		var got []byte
		for _, p := range seen.Parts {
			if p.Data != nil {
				got = p.Data
			}
		}
		if _, gw, gh := size(got); gw != sentW || gh != sentH {
			r.errorf("%s: sent as %d by %d, want %d by %d", what, gw, gh, sentW, sentH)
		}
		var want []*modelv1alpha1.Shrunk
		if sentW != w {
			want = []*modelv1alpha1.Shrunk{{Input: 1, Width: uint32(w), Height: uint32(h), SentWidth: uint32(sentW), SentHeight: uint32(sentH)}} //nolint:gosec // small
		}
		if len(res.GetShrunk()) != len(want) || len(want) == 1 && !proto.Equal(res.GetShrunk()[0], want[0]) {
			r.errorf("%s: shrunk %v, want %v", what, res.GetShrunk(), want)
		}
	}
	over := limit + 64
	check("a task's side below the driver's", uint32(limit/2), limit, 16, limit/2)
	check("a task's side above the driver's", uint32(limit*4), over, 16, limit)
	check("no side of the task", 0, over, 16, limit)
	check("a picture smaller than the side", uint32(limit), 40, 16, 40)
}

func endings(r *run) {
	res, _ := r.answered("free text cut by the token limit", r.send(r.marked(standin.Cut, "half a sen")))
	if !res.GetCut() || res.GetText() != "half a sen" {
		r.errorf("a cut free text: %q, cut %v", res.GetText(), res.GetCut())
	}
	zero := func(what string, a *modelv1alpha1.Attempt) {
		if a != nil && a.GetUsage().GetOutputTokens() != standin.OutputTokens {
			r.errorf("%s: the Attempt counts %v", what, a.GetUsage())
		}
	}
	for _, c := range []struct {
		what    string
		b       standin.Behaviour
		content string
		schema  bool
		want    string
	}{
		{"cut with thinking and no text", standin.CutThinking, "", false, "cut"},
		{"a cut answer with a schema", standin.Cut, `{"title":"x","total":1,"kind":"photo"}`, true, "cut"},
		{"a filter", standin.Filtered, "", false, "declined"},
		{"a refusal of the model", standin.Refused, "", false, "declined"},
		{"an unknown way to end", standin.UnknownStop, "text", false, "engine"},
		{"no text at all", standin.OK, " \n ", false, "unfit"},
		{"half a JSON value", standin.OK, `{"title":"x","total":`, true, "unfit"},
		{"two JSON values", standin.OK, `{"title":"x","total":1,"kind":"photo"}{}`, true, "unfit"},
		{"a property missing", standin.OK, `{"title":"x","total":1}`, true, "unfit"},
		{"a property too many", standin.OK, `{"title":"x","total":1,"kind":"photo","more":1}`, true, "unfit"},
		{"a property named twice", standin.OK, `{"title":"x","title":"y","total":1,"kind":"photo"}`, true, "unfit"},
		{"another type", standin.OK, `{"title":"x","total":"1","kind":"photo"}`, true, "unfit"},
		{"a value outside the enum", standin.OK, `{"title":"x","total":1,"kind":"cat"}`, true, "unfit"},
		{"words around the value", standin.OK, "```json\n{}\n```", true, "unfit"},
	} {
		if c.schema && !r.caps.GetAnswerSchema() {
			continue
		}
		q := r.marked(c.b, c.content)
		if c.schema {
			q = r.withSchema(c.b, c.content)
		}
		zero(c.what, r.sent(c.what, r.send(q), c.want))
	}
}

func serviceErrors(r *run) {
	for _, c := range []struct {
		b    standin.Behaviour
		want string
		none bool // no model ran: the tokens are zero
	}{
		{standin.Busy, "quota", true},
		{standin.BusyRetry, "quota", true},
		{standin.NoKey, "denied", true},
		{standin.Forbidden, "denied", true},
		{standin.NoModel, "denied", true},
		{standin.TooLong, "bound", true},
		{standin.TooLongNamed, "bound", true},
		{standin.TooLarge, "bound", true},
		{standin.Broken, "engine", false},
		{standin.Loading, "engine", false},
		{standin.Garbage, "engine", false},
	} {
		a := r.sent(string(c.b), r.send(r.marked(c.b, "")), c.want)
		if a == nil {
			continue
		}
		u := a.GetUsage()
		if c.none && (u.InputTokens == nil || u.OutputTokens == nil || u.GetInputTokens() != 0 || u.GetOutputTokens() != 0) {
			r.errorf("%s: no model ran, and the Attempt counts %v", c.b, u)
		}
		if !c.none && (u.GetInputTokens() != 0 || u.GetOutputTokens() != 0 || u != nil && (u.InputTokens != nil || u.OutputTokens != nil)) {
			r.errorf("%s: nothing was counted, not known is not zero, and the Attempt says %v", c.b, u)
		}
		switch {
		case c.b == standin.BusyRetry && a.GetRetryAfterMs() != standin.RetryAfterSeconds*1000:
			r.errorf("%s: retry_after_ms %d, want %d", c.b, a.GetRetryAfterMs(), standin.RetryAfterSeconds*1000)
		case c.b != standin.BusyRetry && a.RetryAfterMs != nil:
			r.errorf("%s: retry_after_ms though the service named none", c.b)
		}
	}
	r.works("after the errors of the service")
}

func redirect(r *run) {
	before := r.o.Stand.Redirected()
	r.sent("a redirect", r.send(r.marked(standin.Redirect, "")), "engine")
	if n := r.o.Stand.Redirected() - before; n != 0 {
		r.errorf("the redirect was followed %d times", n)
	}
}

func (r *run) wall() time.Duration {
	wall := time.Duration(r.caps.GetLimits().GetWallMs()) * time.Millisecond //nolint:gosec // a limit
	if wall > r.o.MaxWall {
		r.skip(fmt.Sprintf("wall_ms is %d: start the driver with at most %d", r.caps.GetLimits().GetWallMs(), r.o.MaxWall.Milliseconds()))
	}
	return wall
}

func stall(r *run) {
	wall := r.wall()
	start := time.Now()
	c := r.send(r.marked(standin.Stall, ""))
	r.sent("a service that never answers", c, "slow")
	if took := time.Since(start); took > wall+10*time.Second {
		r.errorf("it took %s with a wall of %s", took, wall)
	}
	r.works("after a stall")
}

// held starts a call that the service never answers, waits until the service has it, and returns the request and the function that
// gives the call up and waits for it.
func (r *run) held() (*standin.Seen, func()) {
	before := r.o.Stand.Count()
	ctx, cancel := context.WithCancel(r.ctx)
	done := make(chan error, 1)
	q := r.marked(standin.Stall, "")
	go func() {
		_, err := model.Send(ctx, r.c, q)
		done <- err
	}()
	end := time.Now().Add(10 * time.Second)
	for r.o.Stand.Count() == before {
		if time.Now().After(end) {
			cancel()
			r.fatalf("the request did not reach the service: %v", <-done)
		}
		time.Sleep(2 * time.Millisecond)
	}
	return r.o.Stand.Since(before)[0], func() {
		cancel()
		<-done //nolint:errcheck // the error of a call that was given up says nothing
	}
}

func cancelled(r *run) {
	wall := time.Duration(r.caps.GetLimits().GetWallMs()) * time.Millisecond //nolint:gosec // a limit
	seen, giveUp := r.held()
	giveUp()
	start := time.Now()
	select {
	case <-seen.Closed():
		if wall > time.Second && time.Since(start) >= wall-500*time.Millisecond {
			r.errorf("the request was closed by the wall time, not by the caller going away")
		}
	case <-time.After(min(wall, 10*time.Second) / 2):
		r.errorf("the caller went away and the request to the service stays open")
	}
	r.works("after a caller that went away")
}

func busy(r *run) {
	places := int(r.caps.GetLimits().GetConcurrency())
	if places > 4 {
		r.skip("more than 4 places")
	}
	var release []func()
	defer func() {
		for _, f := range release {
			f()
		}
	}()
	for range places {
		_, giveUp := r.held()
		release = append(release, giveUp)
	}
	r.unsent("a call while every place is taken", r.send(r.marked(standin.OK, "")), "busy")
	for _, f := range release {
		f()
	}
	release = nil
	// The place is free once the driver saw that the caller is gone.
	end := time.Now().Add(10 * time.Second)
	for {
		c := r.send(r.marked(standin.OK, "free"))
		if _, reason := model.Classify(c.err); reason != "busy" || time.Now().After(end) {
			r.answered("a call after the places are free", c)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// raw sends exactly these messages.
func (r *run) raw(msgs ...*modelv1alpha1.GenerateRequest) outcome {
	before := r.o.Stand.Count()
	ctx, cancel := context.WithTimeout(r.ctx, r.o.CallTimeout)
	defer cancel()
	stream := r.c.Generate(ctx)
	for _, m := range msgs {
		if stream.Send(m) != nil {
			break // the answer says why
		}
	}
	res, err := stream.CloseAndReceive()
	c := outcome{err: err, seen: r.o.Stand.Since(before)}
	if err == nil {
		c.res = res.Msg
	}
	return c
}

func taskMessage(t *modelv1alpha1.Task) *modelv1alpha1.GenerateRequest {
	return &modelv1alpha1.GenerateRequest{Content: &modelv1alpha1.GenerateRequest_Task{Task: t}}
}

func chunkMessage(b []byte) *modelv1alpha1.GenerateRequest {
	return &modelv1alpha1.GenerateRequest{Content: &modelv1alpha1.GenerateRequest_Chunk{Chunk: b}}
}

func wrongRequests(r *run) {
	good := r.marked(standin.OK, "").Task
	change := func(f func(*modelv1alpha1.Task)) *modelv1alpha1.GenerateRequest {
		t := proto.CloneOf(good)
		f(t)
		return taskMessage(t)
	}
	r.unsent("no message", r.raw(), "schema")
	r.unsent("a chunk first", r.raw(chunkMessage([]byte("x"))), "schema")
	r.unsent("an empty message", r.raw(&modelv1alpha1.GenerateRequest{}), "schema")
	r.unsent("two tasks", r.raw(taskMessage(good), taskMessage(good)), "schema")
	r.unsent("a chunk with no picture", r.raw(taskMessage(good), chunkMessage([]byte("x"))), "schema")
	for what, f := range map[string]func(*modelv1alpha1.Task){
		"no instructions":           func(t *modelv1alpha1.Task) { t.Instructions = nil },
		"no version":                func(t *modelv1alpha1.Task) { t.Instructions.Version = "" },
		"a version of two lines":    func(t *modelv1alpha1.Task) { t.Instructions.Version = "a\nb" },
		"no input":                  func(t *modelv1alpha1.Task) { t.Inputs = nil },
		"an input with nothing":     func(t *modelv1alpha1.Task) { t.Inputs = append(t.Inputs, &modelv1alpha1.Input{}) },
		"an empty text":             func(t *modelv1alpha1.Task) { t.Inputs = append(t.Inputs, textInput("")) },
		"no token limit":            func(t *modelv1alpha1.Task) { t.MaxOutputTokens = 0 },
		"no reach":                  func(t *modelv1alpha1.Task) { t.AllowedReach = 0 },
		"a reach that is not known": func(t *modelv1alpha1.Task) { t.AllowedReach = 9 },
	} {
		r.unsent(what, r.raw(change(f)), "schema")
	}
	if len(r.caps.GetPictureTypes()) > 0 {
		data := pngPicture(8, 8, "d")
		with := change(func(t *modelv1alpha1.Task) {
			t.Inputs = append(t.Inputs, &modelv1alpha1.Input{Content: &modelv1alpha1.Input_Picture{
				Picture: &modelv1alpha1.Picture{Size: uint64(len(data)), MediaType: "image/png"},
			}})
		})
		r.unsent("fewer bytes than the size", r.raw(with, chunkMessage(data[:len(data)-1])), "schema")
		r.unsent("more bytes than the size", r.raw(with, chunkMessage(data), chunkMessage([]byte("x"))), "schema")
		r.unsent("a picture with no bytes", r.raw(with), "schema")
		c := r.raw(with, chunkMessage(data[:7]), chunkMessage(nil), chunkMessage(data[7:]))
		r.answered("a picture in three chunks", c)
	}
}

func textInput(s string) *modelv1alpha1.Input {
	return &modelv1alpha1.Input{Content: &modelv1alpha1.Input_Text{Text: s}}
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
		q := r.marked(standin.OK, "")
		q.Task.AnswerSchema = s
		r.unsent("a schema with "+what, r.send(q), "schema")
	}
}

func reach(r *run) {
	have := r.caps.GetData().GetReach()
	q := r.marked(standin.OK, "")
	q.Task.AllowedReach = have
	r.answered("a call that allows the driver's reach", r.send(q))
	if have == modelv1alpha1.Reach_REACH_MACHINE {
		r.skip("the driver's reach is the narrowest: no call can allow less")
	}
	q = r.marked(standin.OK, "")
	q.Task.AllowedReach = have - 1
	if len(r.caps.GetPictureTypes()) > 0 {
		addPicture(q, "image/png", pngPicture(8, 8, "e"))
	}
	r.unsent("a call that allows less than the driver's reach", r.send(q), "reach")
}

func regions(r *run) {
	d := r.caps.GetData()
	q := r.marked(standin.OK, "")
	q.Task.AllowedRegions = []string{"atoom-kit-nowhere"}
	if d.GetReach() != modelv1alpha1.Reach_REACH_HOSTED {
		r.answered("a list of regions to a driver that is not hosted", r.send(q))
		return
	}
	r.unsent("regions that are not the driver's", r.send(q), "reach")
	if len(d.GetRegions()) == 0 {
		return
	}
	q = r.marked(standin.OK, "")
	q.Task.AllowedRegions = append(slices.Clone(d.GetRegions()), "atoom-kit-nowhere")
	r.answered("every region of the driver and one more", r.send(q))
	q = r.marked(standin.OK, "")
	q.Task.AllowedRegions = append([]string{"atoom-kit-nowhere"}, d.GetRegions()[1:]...)
	r.unsent("one region of the driver missing", r.send(q), "reach")
}

func limits(r *run) {
	l := r.caps.GetLimits()
	q := r.marked(standin.OK, "")
	q.Task.MaxOutputTokens = l.GetOutputTokens() + 1
	r.unsent("a token more than output_tokens", r.send(q), "bound")

	if n := l.GetTextBytes(); n <= 3<<20 {
		t := r.marked(standin.OK, "").Task
		have := len(t.Instructions.Text) + len(t.Inputs[0].GetText())
		if int(n) > have {
			t.Inputs = append(t.Inputs, textInput(strings.Repeat("a", int(n)-have+1)))
			r.unsent("a byte more than text_bytes", r.raw(taskMessage(t)), "bound")
		}
	}

	if n := l.GetAnswerBytes(); n < 2<<20 {
		r.sent("an answer over answer_bytes", r.send(r.marked(standin.RepeatLetter, strconv.FormatUint(n+1, 10))), "bound")
	}

	// More than any answer of answer_bytes can take, however it is escaped, with room for the rest of the response: the driver
	// stops reading. What follows the space is a good answer, so a driver that reads it all gives it.
	size := 6*l.GetAnswerBytes() + 9<<20
	r.sent("a response far over answer_bytes", r.send(r.marked(standin.Oversized, strconv.FormatUint(size, 10))), "bound")

	if len(r.caps.GetPictureTypes()) == 0 {
		return
	}
	if n := l.GetPictures(); n <= 64 {
		q = r.marked(standin.OK, "")
		for range n + 1 {
			addPicture(q, "image/png", pngPicture(4, 4, "f"))
		}
		r.unsent("a picture more than pictures", r.send(q), "bound")
	}
	t := r.marked(standin.OK, "").Task
	t.Inputs = append(t.Inputs, &modelv1alpha1.Input{Content: &modelv1alpha1.Input_Picture{
		Picture: &modelv1alpha1.Picture{Size: l.GetPictureBytes() + 1, MediaType: "image/png"},
	}})
	r.unsent("a byte more than picture_bytes", r.raw(taskMessage(t)), "bound")
	r.unsent("a picture that claims huge dimensions", r.send(addPicture(r.marked(standin.OK, ""), "image/png", hugePNG())), "bound")
}

func badPictures(r *run) {
	r.pictures()
	good := pngPicture(16, 16, "g")
	for _, c := range []struct {
		what, kind string
		data       []byte
		want       string
	}{
		{"a media type the port does not take", "image/gif", good, "kind"},
		{"bytes of another kind", "image/png", []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;"), "kind"},
		{"a picture cut short", "image/png", good[:45], "broken"},
		{"a JPEG with nothing in it", "image/jpeg", []byte{0xff, 0xd8, 0xff, 0xd9}, "broken"},
	} {
		r.unsent(c.what, r.send(addPicture(r.marked(standin.OK, ""), c.kind, c.data)), c.want)
	}
	r.unsent("an empty picture", r.send(addPicture(r.marked(standin.OK, ""), "image/png", nil)), "kind")
}

func noEcho(r *run) {
	const word = "atoomkitsecretword"
	question := func(b standin.Behaviour, content string) *model.Request {
		q := model.NewRequest("instructions "+word, version, 10, modelv1alpha1.Reach_REACH_HOSTED)
		q.Text(word + " " + standin.Mark(b, content))
		q.Task.AnswerSchema = `{"type":"string","description":"` + word + `"}`
		if !r.caps.GetAnswerSchema() {
			q.Task.AnswerSchema = ""
		}
		return q
	}
	for _, b := range []standin.Behaviour{
		standin.Cut, standin.CutThinking, standin.Filtered, standin.Refused, standin.UnknownStop, standin.Busy, standin.NoKey,
		standin.Forbidden, standin.NoModel, standin.TooLong, standin.TooLongNamed, standin.TooLarge, standin.Broken, standin.Loading, standin.Garbage,
	} {
		c := r.send(question(b, `"`+word))
		if holds(c.err, word) {
			r.errorf("%s: the refusal holds a word of the input or of the answer", b)
		}
	}
	q := r.request().Text("x")
	q.Task.AnswerSchema = `{"` + word + `":1}`
	if c := r.send(q); holds(c.err, word) {
		r.errorf("the refusal of a schema holds a word of it")
	}
}

func dirty(s string) bool {
	return strings.ContainsFunc(s, func(c rune) bool {
		return c != '\n' && c != '\t' && (unicode.IsControl(c) || c >= '\u202a' && c <= '\u202e' || c >= '\u2066' && c <= '\u2069' || c >= 0xe0000 && c <= 0xe007f)
	})
}

func controls(r *run) {
	res, _ := r.answered("an answer with control characters", r.send(r.marked(standin.OK, "a\x00b\x1b[31mc\u202ed\r\ne\tf\u2067g\U000e0001h\U000e007f \u200e\u200f\u061c")))
	if dirty(res.GetText()) || !strings.HasPrefix(res.GetText(), "ab") {
		r.errorf("the text %q", res.GetText())
	}
	if !strings.HasSuffix(res.GetText(), "gh \u200e\u200f\u061c") {
		r.errorf("the direction marks are gone: %q", res.GetText())
	}
	if !r.caps.GetAnswerSchema() {
		return
	}
	q := r.marked(standin.OK, `{"a\u202eb":"c\u0000d\u202ee"}`)
	q.Task.AnswerSchema = `{"type":"object","additionalProperties":false,"required":["ab"],"properties":{"ab":{"type":"string"}}}`
	res, _ = r.answered("a JSON answer that hides control characters in escapes", r.send(q))
	if res.GetText() != `{"ab":"cde"}` {
		r.errorf("the text %q", res.GetText())
	}
}

func credential(r *run) {
	_, seen := r.answered("a question", r.send(r.marked(standin.OK, "")))
	want := ""
	if r.o.Token != "" {
		want = "Bearer " + r.o.Token
	}
	if seen.Authorization != want {
		r.errorf("the Authorization header is not the one the driver was given")
	}
}
