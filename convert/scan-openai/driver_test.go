package scanopenai_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/convert"
	"atoom.id/convert/conformance"
	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
	"atoom.id/convert/gen/atoom/convert/v1alpha1/convertv1alpha1connect"
	scanopenai "atoom.id/convert/scan-openai"
	"atoom.id/convert/scan-openai/internal/scantest"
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

type setup struct {
	stand *scantest.Server
	url   string
	logs  *logged
}

func newStand(t *testing.T) setup {
	t.Helper()
	s := setup{stand: &scantest.Server{}, logs: &logged{}}
	srv := httptest.NewServer(s.stand)
	t.Cleanup(srv.Close)
	s.url = srv.URL
	return s
}

func (s setup) options() scanopenai.Options {
	var o scanopenai.Options
	o.Client.Address, o.Client.Model, o.Client.EngineVersion, o.Client.Service = s.url, "stand-in", "1", "local"
	o.Client.Reach, o.Client.Logger = model.ReachMachine, slog.New(slog.NewTextHandler(s.logs, nil))
	return o
}

func serve(t *testing.T, o scanopenai.Options) convertv1alpha1connect.ConvertServiceClient {
	t.Helper()
	d, err := scanopenai.New(o)
	if err != nil {
		t.Fatal(err)
	}
	path, h := d.Handler()
	c, stop := conformance.InProcess(path, h)
	t.Cleanup(stop)
	return c
}

func send(t *testing.T, c convertv1alpha1connect.ConvertServiceClient, src *convertv1alpha1.Source, data []byte) (*convertv1alpha1.ConvertResponse, error) {
	t.Helper()
	if src == nil {
		src = &convertv1alpha1.Source{}
	}
	if src.MediaType == "" {
		src.MediaType = "image/png"
	}
	src.Size = uint64(len(data))
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	return convert.Send(ctx, c, src, bytes.NewReader(data))
}

func TestOnePictureGivesOnePieceWithItsEngine(t *testing.T) {
	s := newStand(t)
	c := serve(t, s.options())
	for mediaType, data := range map[string][]byte{"image/png": scantest.PNG("Straat 1\nабв"), "image/jpeg": scantest.JPEG("Straat 1\nабв")} {
		res, err := send(t, c, &convertv1alpha1.Source{MediaType: mediaType}, data)
		if err != nil {
			t.Fatal(err)
		}
		p := res.GetPieces()
		if len(p) != 1 || p[0].GetText() != "Straat 1\nабв" || p[0].GetPage() != 1 {
			t.Fatalf("pieces %v", p)
		}
		e := res.GetEngine()
		if !e.GetGenerated() || e.GetModel() != "stand-in" || e.GetInstructions() != "scan-1" || e.GetService() != "local" {
			t.Errorf("engine %v", e)
		}
		if res.GetUsage().GetInputTokens() != 100 || res.GetExtent().GetPagesRead() != 1 || res.GetExtent().GetTextCut() {
			t.Errorf("usage %v, extent %v", res.GetUsage(), res.GetExtent())
		}
	}
	for _, r := range s.stand.Seen() {
		if r.Parts != 1 || !strings.Contains(r.System, "Write down all text") || r.MaxTokens != scanopenai.DefaultOutputTokens {
			t.Errorf("the server got %+v", r)
		}
	}
}

// What the server does, and what the host then reads. No refusal and no log line holds a word of the picture or of the server.
func TestEndings(t *testing.T) {
	const secret = "zyzzyva"
	s := newStand(t)
	o := s.options()
	l := scanopenai.DefaultLimits()
	l.WallMs = 2000
	o.Client.Limits = l
	c := serve(t, o)
	for name, want := range map[string]struct {
		text   string
		reason string
		sent   bool
		pieces int
		cut    bool
		unread bool
	}{
		"no text":            {text: "", pieces: 0},
		"cut with text":      {text: "!cut " + secret, pieces: 1, cut: true},
		"cut before text":    {text: "!cut ", pieces: 0, cut: true},
		"a loop":             {text: "!loop " + secret + "\n", pieces: 1, unread: true},
		"filtered":           {text: "!filtered " + secret, reason: "declined", sent: true},
		"an empty answer":    {text: "!empty " + secret, reason: "killed", sent: true},
		"too many requests":  {text: "!429 " + secret, reason: "quota", sent: true},
		"no credential":      {text: "!401 " + secret, reason: "denied", sent: true},
		"a failing server":   {text: "!500 " + secret, reason: "killed", sent: true},
		"a loading server":   {text: "!503 " + secret, reason: "engine", sent: true},
		"a server that dies": {text: "!dies " + secret, reason: "killed", sent: true},
		"a silent server":    {text: "!stall " + secret, reason: "slow", sent: true},
	} {
		t.Run(name, func(t *testing.T) {
			res, err := send(t, c, nil, scantest.PNG(want.text))
			if want.reason == "" {
				if err != nil {
					t.Fatal(err)
				}
				e := res.GetExtent()
				if len(res.GetPieces()) != want.pieces || e.GetTextCut() != want.cut || e.GetTextUnread() != want.unread {
					t.Fatalf("pieces %d, text_cut %v, text_unread %v", len(res.GetPieces()), e.GetTextCut(), e.GetTextUnread())
				}
				return
			}
			_, reason := convert.Classify(err)
			a, sent := convert.AttemptOf(err)
			if reason != want.reason || sent != want.sent {
				t.Fatalf("reason %q, sent %v: %v", reason, sent, err)
			}
			if a.GetBuild() == "" || !a.GetEngine().GetGenerated() {
				t.Errorf("attempt %v", a)
			}
			if reason == "quota" && a.GetRetryAfterMs() != 7000 {
				t.Errorf("retry after %d ms", a.GetRetryAfterMs())
			}
			if strings.Contains(err.Error(), secret) {
				t.Errorf("the refusal holds a word of the file")
			}
		})
	}
	if strings.Contains(s.logs.text(), secret) {
		t.Error("a log line holds a word of the file")
	}
}

func TestADriverOnTheNetworkNeedsTheReach(t *testing.T) {
	s := newStand(t)
	o := s.options()
	o.Client.Reach = model.ReachNetwork
	c := serve(t, o)
	_, err := send(t, c, nil, scantest.PNG("a"))
	if _, reason := convert.Classify(err); reason != "reach" || len(s.stand.Seen()) != 0 {
		t.Fatalf("%v, %d requests", err, len(s.stand.Seen()))
	}
	if _, err := send(t, c, &convertv1alpha1.Source{AllowedReach: convertv1alpha1.Reach_REACH_NETWORK}, scantest.PNG("a")); err != nil {
		t.Fatal(err)
	}
	caps, err := c.Capabilities(t.Context(), connect.NewRequest(&convertv1alpha1.CapabilitiesRequest{}))
	if err != nil || caps.Msg.GetData().GetReach() != convertv1alpha1.Reach_REACH_NETWORK || caps.Msg.GetData().GetDestination() == "" {
		t.Fatalf("%v %v", caps, err)
	}
}

func TestTheInstructionsFileReplacesTheWords(t *testing.T) {
	s := newStand(t)
	o := s.options()
	o.InstructionsFile = filepath.Join(t.TempDir(), "words")
	if err := os.WriteFile(o.InstructionsFile, []byte("Read it."), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := send(t, serve(t, o), nil, scantest.PNG("a"))
	if err != nil {
		t.Fatal(err)
	}
	if v := res.GetEngine().GetInstructions(); !strings.HasPrefix(v, "file-sha256:") || s.stand.Seen()[0].System != "Read it." {
		t.Errorf("version %q, system %q", v, s.stand.Seen()[0].System)
	}
	for name, content := range map[string]string{"empty": " \n", "too long": strings.Repeat("a", 17<<10), "no text": "\xff"} {
		if err := os.WriteFile(o.InstructionsFile, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := scanopenai.New(o); err == nil {
			t.Errorf("%s: started", name)
		}
	}
}

// An answer far above text_bytes is cut and marked.
func TestAVeryLongAnswerIsCut(t *testing.T) {
	long := strings.Repeat("word ", 40_000)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{ //nolint:errchkjson // a test
			"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"content": long}}},
		})
	}))
	t.Cleanup(srv.Close)
	o := newStand(t).options()
	o.Client.Address, o.TextBytes = srv.URL, 1<<10
	res, err := send(t, serve(t, o), nil, scantest.PNG("a"))
	if err != nil || !res.GetExtent().GetTextCut() || len(res.GetPieces()) != 1 || len(res.GetPieces()[0].GetText()) > 1<<10 {
		t.Fatalf("%v %v", res.GetExtent(), err)
	}
}

// The model gets stuck after the good text: the start is kept with one of the repeats, and the host is told that text is missing
// and that a higher limit would not help. A driver that keeps loops asks for one piece, and says the build of before.
func TestALoopIsEndedAndItsStartKept(t *testing.T) {
	s := newStand(t)
	const page = "!loop Straat 1\nабв\n"
	builds := map[bool]string{}
	for _, keep := range []bool{false, true} {
		o := s.options()
		o.KeepLoops = keep
		res, err := send(t, serve(t, o), nil, scantest.PNG(page))
		if err != nil || len(res.GetPieces()) != 1 {
			t.Fatalf("keep %v: %v %v", keep, res.GetPieces(), err)
		}
		text, e := res.GetPieces()[0].GetText(), res.GetExtent()
		builds[keep] = res.GetBuild()
		switch {
		case keep && (!e.GetTextCut() || e.GetTextUnread() || len(text) < 5000):
			t.Errorf("kept: %d bytes, %v", len(text), e)
		case !keep && (e.GetTextCut() || !e.GetTextUnread() || text != "Straat 1\nабв\nthe same line again"):
			t.Errorf("ended: %q, %v", text, e)
		}
	}
	if builds[false] == builds[true] {
		t.Error("the two have one build")
	}
	if r := s.stand.Seen(); !r[0].Stream || r[1].Stream {
		t.Error("only the driver that ends loops asks for pieces")
	}
}
