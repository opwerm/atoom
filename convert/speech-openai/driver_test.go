package speechopenai_test

import (
	"bytes"
	"context"
	"log/slog"
	"math"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"atoom.id/convert"
	"atoom.id/convert/conformance"
	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
	"atoom.id/convert/gen/atoom/convert/v1alpha1/convertv1alpha1connect"
	speechopenai "atoom.id/convert/speech-openai"
	"atoom.id/convert/speech-openai/internal/speechtest"
	"atoom.id/model"
)

type logged struct {
	mu sync.Mutex
	bytes.Buffer
}

func (l *logged) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.Buffer.Write(p)
}

func (l *logged) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.String()
}

func options(t *testing.T, stand *speechtest.Server, logs *logged) speechopenai.Options {
	t.Helper()
	srv := httptest.NewServer(stand)
	t.Cleanup(srv.Close)
	o := speechopenai.Options{Language: speechopenai.LanguageAuto}
	o.Client.Address, o.Client.Model, o.Client.EngineVersion, o.Client.Service = srv.URL, "stand-in", "1", "local"
	o.Client.Reach, o.Client.Logger = model.ReachMachine, slog.New(slog.NewTextHandler(logs, nil))
	return o
}

func serve(t *testing.T, o speechopenai.Options) convertv1alpha1connect.ConvertServiceClient {
	t.Helper()
	d, err := speechopenai.New(o)
	if err != nil {
		t.Fatal(err)
	}
	path, h := d.Handler()
	c, stop := conformance.InProcess(path, h)
	t.Cleanup(stop)
	return c
}

func send(t *testing.T, c convertv1alpha1connect.ConvertServiceClient, mediaType string, data []byte, languages ...string) (*convertv1alpha1.ConvertResponse, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	return convert.Send(ctx, c, &convertv1alpha1.Source{Size: uint64(len(data)), MediaType: mediaType, Languages: languages}, bytes.NewReader(data))
}

func TestAVoiceMessageGivesItsSegmentsWithTheirTimes(t *testing.T) {
	stand := &speechtest.Server{}
	c := serve(t, options(t, stand, &logged{}))
	res, err := send(t, c, "audio/ogg", speechtest.File("audio/ogg", "goedemorgen"+speechtest.Separator+speechtest.Separator+"tot straks"))
	if err != nil {
		t.Fatal(err)
	}
	p := res.GetPieces()
	if len(p) != 2 || p[0].GetText() != "goedemorgen" || p[1].GetTime().GetStartMs() != 2000 || p[1].GetTime().GetEndMs() != 3000 {
		t.Fatalf("pieces %v", p)
	}
	if p[0].GetLanguage() != "nl" || math.Abs(p[0].GetConfidence()-math.Exp(-0.5)) > 1e-9 || p[0].GetNoSpeech() != 0.25 {
		t.Errorf("piece %v", p[0])
	}
	e := res.GetExtent()
	if e.GetTotalMs() != 3000 || e.GetReadMs() != 3000 || e.GetInputCut() || e.GetTextCut() {
		t.Errorf("extent %v", e)
	}
	if g := res.GetEngine(); !g.GetGenerated() || g.GetModel() != "stand-in" || g.GetService() != "local" {
		t.Errorf("engine %v", g)
	}
	got := stand.Seen()[0]
	if got.Name != "audio.ogg" || got.Model != "stand-in" || got.Format != "verbose_json" || got.Language != "auto" {
		t.Errorf("the server got %+v", got)
	}
}

func TestTheLanguageThatIsSent(t *testing.T) {
	stand := &speechtest.Server{}
	o := options(t, stand, &logged{})
	c := serve(t, o)
	none := o
	none.Language = ""
	d := serve(t, none)
	file := speechtest.File("audio/wav", "a")
	for _, call := range []struct {
		client convertv1alpha1connect.ConvertServiceClient
		hints  []string
		want   string
		sent   bool
	}{
		{c, []string{"nl-NL"}, "nl", true}, {c, []string{"nl", "en"}, "auto", true}, {c, []string{"tlh"}, "auto", true},
		{d, nil, "", false}, {d, []string{"ru"}, "ru", true},
	} {
		if _, err := send(t, call.client, "audio/wav", file, call.hints...); err != nil {
			t.Fatal(err)
		}
		seen := stand.Seen()
		if got := seen[len(seen)-1]; got.Language != call.want || got.HasLanguage != call.sent {
			t.Errorf("hints %v: sent %q %v, want %q %v", call.hints, got.Language, got.HasLanguage, call.want, call.sent)
		}
	}
}

func TestTheLimitOfTimeAndOfText(t *testing.T) {
	o := options(t, &speechtest.Server{}, &logged{})
	o.DurationMs, o.TextBytes = 2000, 1<<10
	c := serve(t, o)
	res, err := send(t, c, "audio/wav", speechtest.File("audio/wav", strings.Join([]string{"one", "two", "three"}, speechtest.Separator)))
	if err != nil {
		t.Fatal(err)
	}
	e := res.GetExtent()
	if len(res.GetPieces()) != 2 || !e.GetInputCut() || e.GetTotalMs() != 3000 || e.GetReadMs() != 2000 || e.GetTextCut() {
		t.Errorf("%d pieces, extent %v", len(res.GetPieces()), e)
	}
	res, err = send(t, c, "audio/wav", speechtest.File("audio/wav", strings.Repeat("word ", 500)))
	if err != nil || !res.GetExtent().GetTextCut() {
		t.Errorf("%v %v", res.GetExtent(), err)
	}
}

// What the server does, and what the host then reads. No refusal and no log line holds a word of the recording or of the server.
func TestEndings(t *testing.T) {
	const secret = "zyzzyva"
	stand, logs := &speechtest.Server{}, &logged{}
	o := options(t, stand, logs)
	o.Wall = 2 * time.Second
	c := serve(t, o)
	for name, want := range map[string]struct {
		text, reason string
	}{
		"too many requests": {"!429 " + secret, "quota"},
		"no credential":     {"!401 " + secret, "denied"},
		"not ready":         {"!503 " + secret, "engine"},
		"fails on the file": {"!500 " + secret, "broken"},
		"no answer":         {"!garbage " + secret, "engine"},
		"sends elsewhere":   {"!redirect " + secret, "engine"},
		"silent":            {"!stall " + secret, "slow"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := send(t, c, "audio/wav", speechtest.File("audio/wav", want.text))
			_, reason := convert.Classify(err)
			a, sent := convert.AttemptOf(err)
			if reason != want.reason || !sent || a.GetBuild() == "" {
				t.Fatalf("reason %q, attempt %v: %v", reason, a, err)
			}
			if strings.Contains(err.Error(), secret) {
				t.Error("the refusal holds a word of the file")
			}
		})
	}
	if strings.Contains(logs.text(), secret) {
		t.Error("a log line holds a word of the file")
	}
	for _, r := range stand.Seen() {
		if r.Path != "/v1/audio/transcriptions" {
			t.Errorf("a request went to %s", r.Path)
		}
	}
}

// A server that cannot read voice messages at all must not make them broken: the known sample fails too.
func TestAServerWithoutAConverterIsTheEnginesFault(t *testing.T) {
	stand := &speechtest.Server{NoConverter: true}
	c := serve(t, options(t, stand, &logged{}))
	_, err := send(t, c, "audio/ogg", speechtest.File("audio/ogg", "a"))
	if _, reason := convert.Classify(err); reason != "engine" || len(stand.Seen()) != 2 {
		t.Fatalf("reason %q, %d requests", reason, len(stand.Seen()))
	}
	if _, err := send(t, c, "audio/wav", speechtest.File("audio/wav", "a")); err != nil {
		t.Fatal(err)
	}
}

// Bytes of another kind, such as a playlist, are never sent.
func TestOnlyRecordingsAreSent(t *testing.T) {
	stand := &speechtest.Server{}
	c := serve(t, options(t, stand, &logged{}))
	for _, call := range [][2]string{
		{"audio/ogg", "#EXTM3U\nfile:///etc/hostname\n"}, {"audio/mp4", "ffconcat version 1.0\n"}, {"audio/wav", string(speechtest.File("audio/ogg", "a"))},
	} {
		_, err := send(t, c, call[0], []byte(call[1]))
		if _, reason := convert.Classify(err); reason != "kind" {
			t.Errorf("%q as %s: %v", call[1], call[0], err)
		}
	}
	if n := len(stand.Seen()); n != 0 {
		t.Errorf("%d requests", n)
	}
}
