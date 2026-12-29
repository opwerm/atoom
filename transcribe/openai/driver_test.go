package openai_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"atoom.id/model"
	"atoom.id/transcribe"
	"atoom.id/transcribe/conformance"
	transcribev1alpha1 "atoom.id/transcribe/gen/atoom/transcribe/v1alpha1"
	"atoom.id/transcribe/gen/atoom/transcribe/v1alpha1/transcribev1alpha1connect"
	"atoom.id/transcribe/openai"
	"atoom.id/transcribe/openai/internal/speechtest"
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

func options(t *testing.T, stand *speechtest.Server, logs *logged) openai.Options {
	t.Helper()
	srv := httptest.NewServer(stand)
	t.Cleanup(srv.Close)
	o := openai.Options{Language: openai.LanguageAuto}
	o.Client.Address, o.Client.Model, o.Client.EngineVersion, o.Client.Service = srv.URL, "stand-in", "1", "local"
	o.Client.Reach, o.Client.Logger = model.ReachMachine, slog.New(slog.NewTextHandler(logs, nil))
	return o
}

func serve(t *testing.T, o openai.Options) transcribev1alpha1connect.TranscribeServiceClient {
	t.Helper()
	d, err := openai.New(o)
	if err != nil {
		t.Fatal(err)
	}
	path, h := d.Handler()
	c, stop := conformance.InProcess(path, h)
	t.Cleanup(stop)
	return c
}

func send(t *testing.T, c transcribev1alpha1connect.TranscribeServiceClient, mediaType string, data []byte, languages ...string) (*transcribev1alpha1.TranscribeResponse, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	return transcribe.Send(ctx, c, &transcribev1alpha1.Source{Size: uint64(len(data)), MediaType: mediaType, Languages: languages}, bytes.NewReader(data))
}

func TestAVoiceMessageGivesItsSegmentsWithTheirTimes(t *testing.T) {
	stand := &speechtest.Server{}
	c := serve(t, options(t, stand, &logged{}))
	res, err := send(t, c, "audio/ogg", speechtest.File("audio/ogg", "goedemorgen"+speechtest.Separator+speechtest.Separator+"tot straks"))
	if err != nil {
		t.Fatal(err)
	}
	s := res.GetSegments()
	if len(s) != 2 || s[0].GetText() != "goedemorgen" || s[1].GetTime().GetStartMs() != 2000 || s[1].GetTime().GetEndMs() != 3000 {
		t.Fatalf("segments %v", s)
	}
	if res.GetLanguage() != "nl" || math.Abs(s[0].GetConfidence()-math.Exp(-0.5)) > 1e-9 || s[0].GetNoSpeech() != 0.25 {
		t.Errorf("language %q, segment %v", res.GetLanguage(), s[0])
	}
	e := res.GetExtent()
	if e.GetTotalMs() != 3000 || e.GetReadMs() != 3000 || e.GetInputCut() || e.GetTextCut() {
		t.Errorf("extent %v", e)
	}
	if g := res.GetEngine(); !g.GetGenerated() || g.GetModel() != "stand-in" || g.GetService() != "local" || g.GetVersion() != "1" || res.GetBuild() == "" {
		t.Errorf("engine %v, build %q", g, res.GetBuild())
	}
	got := stand.Seen()[0]
	if got.Name != "audio.ogg" || got.Model != "stand-in" || got.Format != "verbose_json" || got.Language != "auto" {
		t.Errorf("the server got %+v", got)
	}
}

// The server repeats the language of the recording before for one in which it hears nothing. The answer then has no segment, no
// language and no confidence of one, and is not a refusal.
func TestSilenceHasNoLanguageOfAnEarlierRecording(t *testing.T) {
	for _, setting := range []string{openai.ConfidenceShort, openai.ConfidenceGuessed} {
		stand := &speechtest.Server{}
		o := options(t, stand, &logged{})
		o.LanguageConfidence = setting
		c := serve(t, o)
		res, err := send(t, c, "audio/wav", speechtest.File("audio/wav", "!english hello"))
		if err != nil || res.GetLanguage() != "en" || res.LanguageConfidence == nil {
			t.Fatalf("%v %v", res, err)
		}
		// Nothing at all, and only white space.
		for _, text := range []string{"", "  "} {
			res, err = send(t, c, "audio/wav", speechtest.File("audio/wav", text))
			if err != nil {
				t.Fatal(err)
			}
			if len(res.GetSegments()) != 0 || res.GetLanguage() != "" || res.LanguageConfidence != nil {
				t.Errorf("%s, %q: %v", setting, text, res)
			}
			if res.GetEngine().GetModel() != "stand-in" || res.GetBuild() == "" {
				t.Errorf("%s, %q: no engine: %v", setting, text, res)
			}
		}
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
		client transcribev1alpha1connect.TranscribeServiceClient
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
	if len(res.GetSegments()) != 2 || !e.GetInputCut() || e.GetTotalMs() != 3000 || e.GetReadMs() != 2000 || e.GetTextCut() {
		t.Errorf("%d segments, extent %v", len(res.GetSegments()), e)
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
		"fails on the file": {"!500 " + secret, "killed"},
		"cannot read it":    {"!400 " + secret, "broken"},
		"takes no such":     {"!415 " + secret, "broken"},
		"no answer":         {"!garbage " + secret, "killed"},
		"sends elsewhere":   {"!redirect " + secret, "killed"},
		"dies":              {"!dies " + secret, "killed"},
		"behind a gateway":  {"!502 " + secret, "engine"},
		"silent":            {"!stall " + secret, "slow"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := send(t, c, "audio/wav", speechtest.File("audio/wav", want.text))
			_, reason := transcribe.Classify(err)
			a, sent := transcribe.AttemptOf(err)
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
	if _, reason := transcribe.Classify(err); reason != "engine" || len(stand.Seen()) != 2 {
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
		if _, reason := transcribe.Classify(err); reason != "kind" {
			t.Errorf("%q as %s: %v", call[1], call[0], err)
		}
	}
	if n := len(stand.Seen()); n != 0 {
		t.Errorf("%d requests", n)
	}
}

// What the server's converter would follow is not sent, whatever stands in front of it: a tag is room for any bytes.
func TestNoPlaylistBehindAStartThatLooksLikeARecording(t *testing.T) {
	const list = "ffconcat version 1.0\nfile other.wav\n"
	const hls = "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:1,\nother.ts\n"
	tag := func(body int) string {
		return "ID3\x04\x00\x00" + string([]byte{0, 0, byte(body >> 7), byte(body & 0x7f)}) + strings.Repeat("\x00", body) //nolint:gosec // a test's small tag
	}
	frames := string(speechtest.File("audio/mpeg", ""))
	stand := &speechtest.Server{}
	c := serve(t, options(t, stand, &logged{}))
	for name, call := range map[string][2]string{
		"a tag, then a list":          {"audio/mpeg", tag(0) + list},
		"a padded tag, then a list":   {"audio/mpeg", tag(64) + list},
		"two tags, then a list":       {"audio/mpeg", tag(0) + tag(64) + hls},
		"a tag longer than the file":  {"audio/mpeg", "ID3\x04\x00\x00\x7f\x7f\x7f\x7f" + list},
		"a tag, one frame, a list":    {"audio/mpeg", tag(0) + "\xff\xfb\x90\x00" + list + strings.Repeat(" ", 500)},
		"a sync word, then a list":    {"audio/mpeg", "\xff\xfb" + list},
		"the Ogg word, then a list":   {"audio/ogg", "OggS\n" + list},
		"the FLAC word, then a list":  {"audio/flac", "fLaC\n" + list},
		"a box type, then a list":     {"audio/mp4", "#X\n\nftyp\n" + list},
		"the WAVE words, then a list": {"audio/wav", "RIFF\nAAAWAVE\n" + list},
		"the EBML mark, then a list":  {"audio/webm", "\x1a\x45\xdf\xa3\n" + list},
	} {
		_, err := send(t, c, call[0], []byte(call[1]))
		if _, reason := transcribe.Classify(err); reason != "kind" {
			t.Errorf("%s: %v", name, err)
		}
	}
	if n := len(stand.Seen()); n != 0 {
		t.Fatalf("%d requests", n)
	}
	// The tags of a real file are taken off before it is sent.
	if _, err := send(t, c, "audio/mpeg", []byte(tag(64)+tag(3)+frames)); err != nil {
		t.Fatal(err)
	}
	if got := stand.Seen()[0]; got.Size != len(frames) {
		t.Errorf("the server got %d bytes of %d", got.Size, len(frames))
	}
}

// "broken" is said only when the server has just read a sample of the same container with the same language, and the attempt
// tells whether it did.
func TestTheSampleThatTellsTheFileFromTheServer(t *testing.T) {
	stand := &speechtest.Server{}
	c := serve(t, options(t, stand, &logged{}))
	for _, call := range []struct {
		mediaType, text, reason string
		requests                int
		read                    bool
	}{
		{"audio/wav", "!400 x", "broken", 2, true},
		{"audio/ogg", "!400 x", "broken", 2, true},
		{"audio/mpeg", "!400 x", "broken", 2, true},
		{"audio/mpeg", "!500 x", "killed", 2, true},
		{"audio/mp4", "!400 x", "killed", 1, false},
		{"audio/webm", "!500 x", "killed", 1, false},
		{"audio/flac", "!415 x", "killed", 1, false},
	} {
		before := len(stand.Seen())
		_, err := send(t, c, call.mediaType, speechtest.File(call.mediaType, call.text), "ru")
		_, reason := transcribe.Classify(err)
		a, _ := transcribe.AttemptOf(err)
		seen := stand.Seen()[before:]
		if reason != call.reason || len(seen) != call.requests || a.GetSampleRead() != call.read || (a.SampleRead != nil) != call.read {
			t.Errorf("%s %s: %q, %d requests, attempt %v", call.mediaType, call.text, reason, len(seen), a)
			continue
		}
		if call.requests == 2 {
			if seen[1].Language != "ru" || seen[1].Name != seen[0].Name {
				t.Errorf("%s: the sample was %+v", call.mediaType, seen[1])
			}
		}
	}
}

// The recording was sent and used the time: engine would have the host wait and send the same one for ever.
func TestTheWallTimeEndsAtTheSample(t *testing.T) {
	for name, sent := range map[string]bool{"before it is sent": false, "while the server has it": true} {
		t.Run(name, func(t *testing.T) {
			stand := &speechtest.Server{}
			var requests, tokens atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if requests.Add(1) == 2 {
					_, _ = io.Copy(io.Discard, r.Body)
					<-r.Context().Done()
					return
				}
				stand.ServeHTTP(w, r)
			}))
			t.Cleanup(srv.Close)
			o := options(t, stand, &logged{})
			o.Client.Address, o.Wall = srv.URL, time.Second
			o.Client.Token = func(ctx context.Context) (string, error) {
				if tokens.Add(1) == 2 && !sent {
					<-ctx.Done()
				}
				return "t", nil
			}
			_, err := send(t, serve(t, o), "audio/wav", speechtest.File("audio/wav", "!400 x"), "ru")
			_, reason := transcribe.Classify(err)
			a, told := transcribe.AttemptOf(err)
			if reason != transcribe.ReasonSlow || !told || (a.SampleRead != nil) != sent || a.GetSampleRead() || (requests.Load() == 2) != sent {
				t.Errorf("%v, %d requests, attempt %v", err, requests.Load(), a)
			}
		})
	}
}

// A server that is busy says how long to wait, and the host reads it.
func TestHowLongABusyServerAsksToWait(t *testing.T) {
	for header, want := range map[string]uint64{"7": 7000, "": 0, "soon": 0} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			if header != "" {
				w.Header().Set("Retry-After", header)
			}
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		t.Cleanup(srv.Close)
		o := options(t, &speechtest.Server{}, &logged{})
		o.Client.Address = srv.URL
		_, err := send(t, serve(t, o), "audio/wav", speechtest.File("audio/wav", "x"))
		_, reason := transcribe.Classify(err)
		a, sent := transcribe.AttemptOf(err)
		if reason != transcribe.ReasonQuota || !sent || (a.RetryAfterMs != nil) != (want > 0) || a.GetRetryAfterMs() != want {
			t.Errorf("Retry-After %q: %v, attempt %v", header, err, a)
		}
	}
}

// A recording whose header says it is longer than the driver takes is not sent.
func TestARecordingThatSaysItIsTooLong(t *testing.T) {
	stand := &speechtest.Server{}
	o := options(t, stand, &logged{})
	o.DurationMs, o.MaxDurationMs = 1000, 2000
	c := serve(t, o)
	wav := func(seconds int) []byte { return speechtest.File("audio/wav", strings.Repeat("a", 32000*seconds)) }
	_, err := send(t, c, "audio/wav", wav(3))
	if _, reason := transcribe.Classify(err); reason != "bound" || len(stand.Seen()) != 0 {
		t.Fatalf("%v, %d requests", err, len(stand.Seen()))
	}
	if _, sent := transcribe.AttemptOf(err); sent {
		t.Error("an attempt, though nothing was sent")
	}
	if _, err := send(t, c, "audio/wav", wav(2)); err != nil {
		t.Fatal(err)
	}
}

// The server is asked how sure it is of a language only when it guesses it, as the setting says, and the answer holds the value only
// when it is of the language that the answer names.
func TestHowSureTheServerIsOfTheLanguage(t *testing.T) {
	stand := &speechtest.Server{}
	wav := func(seconds int, text string) []byte {
		return speechtest.File("audio/wav", text+strings.Repeat(" ", 32000*seconds))
	}
	mp3 := speechtest.File("audio/mpeg", "a")
	for _, c := range []struct {
		setting, language, mediaType string
		data                         []byte
		hints                        []string
		sure                         bool
	}{
		{"", "auto", "audio/wav", wav(1, "a"), nil, true},
		{"", "", "audio/wav", wav(1, "a"), nil, true},
		{"", "auto", "audio/wav", wav(1, "a"), []string{"nl", "en"}, true},
		{"", "auto", "audio/wav", wav(31, "a"), nil, false},
		{"", "auto", "audio/mpeg", mp3, nil, false},
		{"", "auto", "audio/wav", wav(1, "a"), []string{"nl"}, false},
		{"", "nl", "audio/wav", wav(1, "a"), nil, false},
		{"never", "auto", "audio/wav", wav(1, "a"), nil, false},
		{"guessed", "auto", "audio/wav", wav(31, "a"), nil, true},
		{"guessed", "auto", "audio/mpeg", mp3, nil, true},
		{"guessed", "auto", "audio/wav", wav(1, "a"), []string{"ru"}, false},
	} {
		o := options(t, stand, &logged{})
		o.Language, o.LanguageConfidence = c.language, c.setting
		res, err := send(t, serve(t, o), c.mediaType, c.data, c.hints...)
		if err != nil {
			t.Fatalf("%+q %q %v: %v", c.setting, c.language, c.hints, err)
		}
		seen := stand.Seen()
		want := "true"
		if c.sure {
			want = "false"
		}
		if seen[len(seen)-1].Probabilities != want || (res.LanguageConfidence != nil) != c.sure || c.sure && res.GetLanguageConfidence() != 0.75 {
			t.Errorf("setting %q, language %q, hints %v, %s of %d bytes: asked %s, answer %v", c.setting, c.language, c.hints,
				c.mediaType, len(c.data), seen[len(seen)-1].Probabilities, res)
		}
	}
	res, err := send(t, serve(t, options(t, stand, &logged{})), "audio/wav", wav(1, "!otherlanguage"))
	if err != nil || res.LanguageConfidence != nil || res.GetLanguage() != "nl" {
		t.Errorf("another language found: %v %v", res, err)
	}
	o := options(t, stand, &logged{})
	o.LanguageConfidence = "sometimes"
	if _, err := openai.New(o); err == nil {
		t.Error("started")
	}
}

// Some taggers leave zeros after a tag, beyond the length it says: they are skipped, up to 64 KiB in all.
func TestZerosAfterATagAreSkipped(t *testing.T) {
	const tag = "ID3\x04\x00\x00\x00\x00\x00\x00"
	frames := string(speechtest.File("audio/mpeg", ""))
	stand := &speechtest.Server{}
	c := serve(t, options(t, stand, &logged{}))
	for name, call := range map[string]struct {
		data  string
		taken bool
	}{
		"1 KiB":                   {tag + strings.Repeat("\x00", 1<<10) + frames, true},
		"64 KiB":                  {tag + strings.Repeat("\x00", 64<<10) + frames, true},
		"two padded tags":         {tag + strings.Repeat("\x00", 9) + tag + strings.Repeat("\x00", 9) + frames, true},
		"64 KiB and one":          {tag + strings.Repeat("\x00", 64<<10+1) + frames, false},
		"more in two parts":       {tag + strings.Repeat("\x00", 40<<10) + tag + strings.Repeat("\x00", 40<<10) + frames, false},
		"zeros with no tag":       {strings.Repeat("\x00", 16) + frames, false},
		"zeros and nothing after": {tag + strings.Repeat("\x00", 16), false},
		"other bytes after a tag": {tag + "\x00\x00 " + frames, false},
	} {
		before := len(stand.Seen())
		_, err := send(t, c, "audio/mpeg", []byte(call.data))
		seen := stand.Seen()[before:]
		if !call.taken {
			if _, reason := transcribe.Classify(err); reason != "kind" || len(seen) != 0 {
				t.Errorf("%s: %v", name, err)
			}
			continue
		}
		if err != nil || len(seen) != 1 || seen[0].Size != len(frames) {
			t.Errorf("%s: %v, %+v", name, err, seen)
		}
	}
}

// A recording with the word of a playlist near its start is not sent, whatever its kind, although it has the structure of a recording.
func TestNoWordOfAPlaylistNearTheStart(t *testing.T) {
	stand := &speechtest.Server{}
	c := serve(t, options(t, stand, &logged{}))
	for _, word := range []string{"<MPD", "#EXTM3U", "ffconcat", `<CompositionPlaylist xmlns="http://www.smpte-ra.org/ns/2067-3/2016">`, "c=IN IP4 127.0.0.1"} {
		for _, mediaType := range openai.MediaTypes() {
			_, err := send(t, c, mediaType, speechtest.File(mediaType, "\n"+word+"\n"))
			if _, reason := transcribe.Classify(err); reason != "kind" || len(stand.Seen()) != 0 {
				t.Errorf("%s with %q: %v", mediaType, word, err)
			}
		}
	}
	// Far into a file the bytes are sound.
	if _, err := send(t, c, "audio/wav", speechtest.File("audio/wav", strings.Repeat(" ", 4<<10)+"ffconcat")); err != nil {
		t.Error(err)
	}
}
