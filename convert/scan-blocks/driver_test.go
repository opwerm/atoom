package scanblocks_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/convert"
	"atoom.id/convert/conformance"
	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
	"atoom.id/convert/gen/atoom/convert/v1alpha1/convertv1alpha1connect"
	scanblocks "atoom.id/convert/scan-blocks"
	"atoom.id/model"
)

const secret = "zyzzyva"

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

// question is what the stand-in of the model got.
type question struct {
	words     string
	picture   image.Image
	maxTokens int
	temp      float64
	system    bool
}

// stand is a stand-in for both servers. A question is answered by the width of its picture, so each block of a test has its own.
type stand struct {
	mu           sync.Mutex
	pieces       string // the pieces of the layout server's answer, as JSON
	build        string
	width        int
	height       int
	layoutStatus int
	answers      map[int]string // by width; "" is the width itself
	seen         []question
	sent         [][]byte      // the bodies of the layout requests
	ended        chan struct{} // gets one value when a stalled request is ended by the driver
	stalled      chan struct{} // gets one value when a request stalls
}

func newStand(width, height int, pieces string) *stand {
	return &stand{
		build: "b1", width: width, height: height, pieces: pieces, answers: map[int]string{},
		ended: make(chan struct{}, 8), stalled: make(chan struct{}, 8),
	}
}

// asked says how many requests each server got. A server that dies can still be at work when the driver has its answer.
func (s *stand) asked() (layout, model int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sent), len(s.seen)
}

func (s *stand) stall(r *http.Request) {
	s.stalled <- struct{}{}
	select {
	case <-r.Context().Done():
		s.ended <- struct{}{}
	case <-time.After(time.Minute):
	}
}

func (s *stand) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	if r.URL.Path == "/v1/layout" {
		s.mu.Lock()
		s.sent = append(s.sent, body)
		status := s.layoutStatus
		s.mu.Unlock()
		switch {
		case status == -1:
			s.stall(r)
		case status != 0:
			if status == http.StatusTooManyRequests {
				w.Header().Set("Retry-After", "7")
			}
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"error":"busy"}`)
		default:
			_, _ = io.WriteString(w, `{"build":"`+s.build+`","width":`+strconv.Itoa(s.width)+`,"height":`+strconv.Itoa(s.height)+`,"pieces":`+s.pieces+`}`)
		}
		return
	}
	var req struct {
		MaxTokens   int     `json:"max_tokens"`
		Temperature float64 `json:"temperature"`
		Messages    []struct {
			Role    string `json:"role"`
			Content []struct {
				Type     string `json:"type"`
				Text     string `json:"text"`
				ImageURL struct {
					URL string `json:"url"`
				} `json:"image_url"`
			} `json:"content"`
		} `json:"messages"`
	}
	_ = json.Unmarshal(body, &req)
	last := req.Messages[len(req.Messages)-1].Content
	if len(last) != 2 || last[0].Type != "image_url" || last[1].Type != "text" {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	_, data, _ := strings.Cut(last[0].ImageURL.URL, "data:image/png;base64,")
	raw, _ := base64.StdEncoding.DecodeString(data)
	img, err := png.Decode(bytes.NewReader(raw))
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	width := img.Bounds().Dx()
	s.mu.Lock()
	s.seen = append(s.seen, question{last[1].Text, img, req.MaxTokens, req.Temperature, len(req.Messages) != 1})
	answer := s.answers[width]
	s.mu.Unlock()
	finish := "stop"
	if answer == "" {
		answer = "w" + strconv.Itoa(width)
	}
	behaviour, rest, _ := strings.Cut(answer, " ")
	switch behaviour {
	case "!cut":
		finish, answer = "length", rest
	case "!loop":
		finish, answer = "length", rest+strings.Repeat("the same line again\n", 500)
	case "!empty":
		answer = ""
	case "!400", "!401", "!429", "!500", "!503":
		code, _ := strconv.Atoi(behaviour[1:])
		w.WriteHeader(code)
		_, _ = io.WriteString(w, `{"error":{"message":"`+rest+`"}}`)
		return
	case "!dies":
		if c, _, err := http.NewResponseController(w).Hijack(); err == nil {
			_ = c.Close()
		}
		return
	case "!stall":
		s.stall(r)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{ //nolint:errchkjson // a test
		"choices": []any{map[string]any{"index": 0, "finish_reason": finish, "message": map[string]any{"content": answer}}},
		"usage":   map[string]any{"prompt_tokens": 100, "completion_tokens": 20},
	})
}

func options(t *testing.T, s *stand) scanblocks.Options {
	t.Helper()
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	var o scanblocks.Options
	o.Client.Address, o.Client.Model, o.Client.EngineVersion, o.Client.Service = srv.URL, "stand-in", "1", "local"
	o.Client.Reach = model.ReachMachine
	o.Layout = scanblocks.Layout{Address: srv.URL, Reach: model.ReachMachine, Build: "b1"}
	return o
}

func serve(t *testing.T, o scanblocks.Options) convertv1alpha1connect.ConvertServiceClient {
	t.Helper()
	d, err := scanblocks.New(o)
	if err != nil {
		t.Fatal(err)
	}
	path, h := d.Handler()
	c, stop := conformance.InProcess(path, h)
	t.Cleanup(stop)
	return c
}

func send(ctx context.Context, c convertv1alpha1connect.ConvertServiceClient, src *convertv1alpha1.Source, data []byte) (*convertv1alpha1.ConvertResponse, error) {
	if src == nil {
		src = &convertv1alpha1.Source{}
	}
	src.MediaType, src.Size = "image/png", uint64(len(data))
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	return convert.Send(ctx, c, src, bytes.NewReader(data))
}

// colourAt gives every pixel of a test page its own colour.
func colourAt(x, y int) color.RGBA {
	return color.RGBA{R: uint8(x), G: uint8(y), B: uint8(x/256*16 + y/256), A: 0xff} //nolint:gosec // wraps on purpose
}

func page(t *testing.T, width, height int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			img.SetRGBA(x, y, colourAt(x, y))
		}
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// part is a box of the page and where it must be in a piece's picture.
type part struct{ x0, y0, x1, y1, atX, atY int }

func compare(t *testing.T, name string, got image.Image, width, height int, parts ...part) {
	t.Helper()
	if got.Bounds() != image.Rect(0, 0, width, height) {
		t.Fatalf("%s: %v, want %d by %d", name, got.Bounds(), width, height)
	}
	for y := range height {
		for x := range width {
			want := color.RGBA{0xff, 0xff, 0xff, 0xff}
			for _, p := range parts {
				if x >= p.atX && x < p.atX+p.x1-p.x0 && y >= p.atY && y < p.atY+p.y1-p.y0 {
					want = colourAt(p.x0+x-p.atX, p.y0+y-p.atY)
				}
			}
			if g := color.RGBAModel.Convert(got.At(x, y)); g != want {
				t.Fatalf("%s: pixel %d,%d is %v, want %v", name, x, y, g, want)
			}
		}
	}
}

func TestTheBlocksAreCutAskedInOrderAndJoined(t *testing.T) {
	s := newStand(400, 300, `[
		{"label":"doc_title","boxes":[[10,0,110,20]],"aligns":[]},
		{"label":"image","boxes":[[0,0,400,300]],"aligns":[]},
		{"label":"table","boxes":[[0,30,200,90]],"aligns":[]},
		{"label":"header_image","boxes":[[0,0,5,5]],"aligns":[]},
		{"label":"footer_image","boxes":[[0,0,5,5]],"aligns":[]},
		{"label":"chart","boxes":[[0,0,5,5]],"aligns":[]},
		{"label":"seal","boxes":[[0,0,5,5]],"aligns":[]},
		{"label":"display_formula","boxes":[[5,100,65,130]],"aligns":[]},
		{"label":"inline_formula","boxes":[[5,100,75,130]],"aligns":[]},
		{"label":"text","boxes":[[0,140,50,150],[60,160,160,170],[7,180,37,190]],"aligns":["center","right"]},
		{"label":"footer","boxes":[[0,200,40,210],[100,220,220,230]],"aligns":["left"]}]`)
	s.answers[200] = "<fcel>a<fcel>b<nl><fcel>c<ecel><nl>"
	s.answers[60] = `\frac{1}{2}`
	o := options(t, s)
	o.Client.Price = &model.Price{Currency: "EUR", InputPerMillionMicros: 1_000_000}
	data := page(t, 400, 300)
	res, err := send(t.Context(), serve(t, o), nil, data)
	if err != nil {
		t.Fatal(err)
	}
	want := "w100\n\na\tb\nc\n\n\\frac{1}{2}\n\nw70\n\nw100\n\nw120"
	if p := res.GetPieces(); len(p) != 1 || p[0].GetText() != want || p[0].GetPage() != 1 {
		t.Fatalf("pieces %q", p)
	}
	u := res.GetUsage()
	if u.GetInputTokens() != 600 || u.GetOutputTokens() != 120 || u.GetCostMicros() != 600 || u.ReasoningTokens != nil {
		t.Errorf("usage %v", u)
	}
	e := res.GetExtent()
	if e.GetTextCut() || e.GetTextUnread() || res.GetEngine().GetInstructions() != "blocks-1" || !res.GetEngine().GetGenerated() {
		t.Errorf("%v %v", e, res.GetEngine())
	}
	if len(s.sent) != 1 || !bytes.Equal(s.sent[0], data) {
		t.Error("the layout server did not get the picture as it came")
	}
	var words []string
	for _, q := range s.seen {
		words = append(words, q.words)
		if q.maxTokens != scanblocks.DefaultOutputTokens || q.temp != 0 || q.system {
			t.Errorf("max_tokens %d, temperature %v, system %v", q.maxTokens, q.temp, q.system)
		}
	}
	if !slices.Equal(words, []string{"OCR:", "Table Recognition:", "Formula Recognition:", "Formula Recognition:", "OCR:", "OCR:"}) {
		t.Fatalf("words %q", words)
	}
	compare(t, "one box", s.seen[0].picture, 100, 20, part{10, 0, 110, 20, 0, 0})
	// The first two parts are centred on 100; the third, of 30, is at the right of 100.
	compare(t, "center and right", s.seen[4].picture, 100, 30,
		part{0, 140, 50, 150, 25, 0}, part{60, 160, 160, 170, 0, 10}, part{7, 180, 37, 190, 70, 20})
	compare(t, "left", s.seen[5].picture, 120, 20, part{0, 200, 40, 210, 0, 0}, part{100, 220, 220, 230, 0, 10})
}

// What the model server does with the second of three blocks, and what the host then reads. No refusal and no log line holds a
// word of the picture or of a server.
func TestWhatOnePieceDoes(t *testing.T) {
	logs := &logged{}
	for name, want := range map[string]struct {
		answer, text, reason string
		cut, unread          bool
		input                *uint64 // nil: not known
	}{
		"a loop":            {answer: "!loop " + secret + "\n", text: "w10\n\n" + secret + "\nthe same line again\n\nw30", unread: true, input: ptr(300)},
		"refused with 400":  {answer: "!400 " + secret, text: "w10\n\nw30", unread: true, input: ptr(200)},
		"nothing":           {answer: "!empty", text: "w10\n\nw30", unread: true, input: ptr(300)},
		"cut with text":     {answer: "!cut " + secret, text: "w10\n\n" + secret + "\n\nw30", cut: true, input: ptr(300)},
		"cut before text":   {answer: "!cut ", text: "w10\n\nw30", cut: true, input: ptr(300)},
		"too many requests": {answer: "!429 " + secret, reason: "quota", input: ptr(100)},
		"no credential":     {answer: "!401 " + secret, reason: "denied", input: ptr(100)},
		"a failing server":  {answer: "!500 " + secret, reason: "killed"},
		"a loading server":  {answer: "!503 " + secret, reason: "engine"},
		"a server that dies": {
			answer: "!dies " + secret, reason: "killed",
		},
		"a silent server": {answer: "!stall " + secret, reason: "slow"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStand(100, 100, `[{"label":"text","boxes":[[0,0,10,10]],"aligns":[]},
				{"label":"text","boxes":[[0,0,20,10]],"aligns":[]},{"label":"text","boxes":[[0,0,30,10]],"aligns":[]}]`)
			s.answers[20] = want.answer
			o := options(t, s)
			o.Client.Logger = slog.New(slog.NewTextHandler(logs, nil))
			l := scanblocks.DefaultLimits()
			l.WallMs = 2000
			o.Client.Limits = l
			res, err := send(t.Context(), serve(t, o), nil, page(t, 100, 100))
			var u *convertv1alpha1.Usage
			if want.reason == "" {
				if err != nil {
					t.Fatal(err)
				}
				e := res.GetExtent()
				if p := res.GetPieces(); len(p) != 1 || p[0].GetText() != want.text || e.GetTextCut() != want.cut || e.GetTextUnread() != want.unread {
					t.Fatalf("pieces %q, text_cut %v, text_unread %v", p, e.GetTextCut(), e.GetTextUnread())
				}
				u = res.GetUsage()
			} else {
				_, reason := convert.Classify(err)
				a, sent := convert.AttemptOf(err)
				if reason != want.reason || !sent || a.GetBuild() == "" {
					t.Fatalf("reason %q, sent %v: %v", reason, sent, err)
				}
				if strings.Contains(err.Error(), secret) {
					t.Error("the refusal holds a word of the server")
				}
				if _, n := s.asked(); n != 2 {
					t.Errorf("%d questions: the page did not end", n)
				}
				u = a.GetUsage()
			}
			if (u.InputTokens == nil) != (want.input == nil) || want.input != nil && u.GetInputTokens() != *want.input {
				// A loop that came in one piece has its count.
				t.Errorf("usage %v", u)
			}
		})
	}
	if strings.Contains(logs.text(), secret) {
		t.Error("a log line holds a word of a server")
	}
}

// A server that takes no piece at all is more likely the wrong one than a page with nothing on it: an empty page would hide it.
func TestAServerThatTakesNoPieceIsNoEmptyPage(t *testing.T) {
	s := newStand(100, 100, `[{"label":"text","boxes":[[0,0,10,10]],"aligns":[]},{"label":"text","boxes":[[0,0,20,10]],"aligns":[]}]`)
	s.answers[10], s.answers[20] = "!400", "!400"
	_, err := send(t.Context(), serve(t, options(t, s)), nil, page(t, 100, 100))
	if _, reason := convert.Classify(err); reason != "killed" {
		t.Fatalf("reason %q: %v", reason, err)
	}
	if _, n := s.asked(); n != 2 {
		t.Errorf("%d questions", n)
	}
}

func ptr(n uint64) *uint64 { return &n }

func TestWhatTheLayoutServerDoes(t *testing.T) {
	const good = `[{"label":"text","boxes":[[0,0,10,10]],"aligns":[]}]`
	for name, c := range map[string]struct {
		change func(*stand)
		reason string
	}{
		"another build":     {func(s *stand) { s.build = "b2" }, "engine"},
		"another width":     {func(s *stand) { s.width = 101 }, "engine"},
		"another height":    {func(s *stand) { s.height = 99 }, "engine"},
		"a box outside":     {func(s *stand) { s.pieces = `[{"label":"text","boxes":[[0,0,101,10]],"aligns":[]}]` }, "killed"},
		"an empty box":      {func(s *stand) { s.pieces = `[{"label":"text","boxes":[[5,0,5,10]],"aligns":[]}]` }, "killed"},
		"an align too many": {func(s *stand) { s.pieces = `[{"label":"text","boxes":[[0,0,10,10]],"aligns":["left"]}]` }, "killed"},
		"no answer at all":  {func(s *stand) { s.pieces = `[` }, "killed"},
		"too many pieces":   {func(s *stand) { s.pieces = "[" + strings.Repeat(good[1:len(good)-1]+",", 1000) + good[1:] }, "killed"},
		"too large":         {func(s *stand) { s.build = strings.Repeat("b", 1<<20) }, "killed"},
		"busy":              {func(s *stand) { s.layoutStatus = 503 }, "engine"},
		"too many requests": {func(s *stand) { s.layoutStatus = 429 }, "quota"},
		"no credential":     {func(s *stand) { s.layoutStatus = 401 }, "denied"},
		"not a picture":     {func(s *stand) { s.layoutStatus = 400 }, "broken"},
		"over its limit":    {func(s *stand) { s.layoutStatus = 413 }, "bound"},
		"fails":             {func(s *stand) { s.layoutStatus = 500 }, "killed"},
		"silent":            {func(s *stand) { s.layoutStatus = -1 }, "slow"},
		"a piece over a limit": {func(s *stand) {
			s.pieces = `[{"label":"text","boxes":[[0,0,100,100],[0,0,100,100]],"aligns":["left"]}]`
		}, "bound"},
		"a redirect to another": {func(s *stand) { s.layoutStatus = 307 }, "killed"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStand(100, 100, good)
			c.change(s)
			o := options(t, s)
			l := scanblocks.DefaultLimits()
			l.WallMs, l.PicturePixels = 2000, 100*100
			o.Client.Limits = l
			_, err := send(t.Context(), serve(t, o), nil, page(t, 100, 100))
			_, reason := convert.Classify(err)
			a, sent := convert.AttemptOf(err)
			_, asked := s.asked()
			if reason != c.reason || !sent || asked != 0 || a.GetUsage().InputTokens == nil || a.GetUsage().GetInputTokens() != 0 {
				t.Fatalf("reason %q, sent %v, %d questions: %v", reason, sent, asked, err)
			}
			if reason == "quota" && a.GetRetryAfterMs() != 7000 {
				t.Errorf("retry after %d ms", a.GetRetryAfterMs())
			}
		})
	}
}

// A server that is not there got nothing, and a picture that cannot be decoded is sent nowhere.
func TestNothingSentIsNoAttempt(t *testing.T) {
	s := newStand(10, 10, `[]`)
	o := options(t, s)
	o.Layout.Address = "http://127.0.0.1:1"
	c := serve(t, o)
	for reason, data := range map[string][]byte{"engine": page(t, 10, 10), "broken": page(t, 10, 10)[:40]} {
		_, err := send(t.Context(), c, nil, data)
		_, got := convert.Classify(err)
		if _, sent := convert.AttemptOf(err); got != reason || sent {
			t.Errorf("%s: %q, sent %v", reason, got, sent)
		}
	}
}

func TestAFileGoesNoFurtherThanAllowed(t *testing.T) {
	for name, far := range map[string]func(*scanblocks.Options){
		"the layout server": func(o *scanblocks.Options) { o.Layout.Reach = model.ReachNetwork },
		"the model server":  func(o *scanblocks.Options) { o.Client.Reach = model.ReachNetwork },
	} {
		t.Run(name, func(t *testing.T) {
			s := newStand(10, 10, `[{"label":"text","boxes":[[0,0,10,10]],"aligns":[]}]`)
			o := options(t, s)
			far(&o)
			c := serve(t, o)
			_, err := send(t.Context(), c, &convertv1alpha1.Source{AllowedReach: convertv1alpha1.Reach_REACH_MACHINE}, page(t, 10, 10))
			sent, asked := s.asked()
			if _, reason := convert.Classify(err); reason != "reach" || sent+asked != 0 {
				t.Fatalf("%v, %d and %d requests", err, sent, asked)
			}
			if _, err := send(t.Context(), c, &convertv1alpha1.Source{AllowedReach: convertv1alpha1.Reach_REACH_NETWORK}, page(t, 10, 10)); err != nil {
				t.Fatal(err)
			}
			caps, err := c.Capabilities(t.Context(), connect.NewRequest(&convertv1alpha1.CapabilitiesRequest{}))
			if err != nil || caps.Msg.GetData().GetReach() != convertv1alpha1.Reach_REACH_NETWORK {
				t.Fatalf("%v %v", caps, err)
			}
		})
	}
	// Two servers are two destinations.
	s := newStand(10, 10, `[]`)
	o := options(t, s)
	o.Layout.Address = "http://127.0.0.1:1"
	caps, err := serve(t, o).Capabilities(t.Context(), connect.NewRequest(&convertv1alpha1.CapabilitiesRequest{}))
	want := "127.0.0.1:1, " + strings.TrimPrefix(o.Client.Address, "http://")
	if err != nil || caps.Msg.GetData().GetDestination() != want {
		t.Fatalf("destination %q, want %q: %v", caps.Msg.GetData().GetDestination(), want, err)
	}
}

// A caller that gives up ends the request that is open, at either server.
func TestAnEndedCallEndsTheRequests(t *testing.T) {
	for name, stallLayout := range map[string]bool{"at the layout server": true, "at the model server": false} {
		t.Run(name, func(t *testing.T) {
			s := newStand(10, 10, `[{"label":"text","boxes":[[0,0,10,10]],"aligns":[]}]`)
			s.answers[10] = "!stall"
			if stallLayout {
				s.layoutStatus = -1
			}
			c := serve(t, options(t, s))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			data := page(t, 10, 10)
			go func() {
				_, err := send(ctx, c, nil, data)
				done <- err
			}()
			<-s.stalled
			cancel()
			select {
			case <-s.ended:
			case <-time.After(10 * time.Second):
				t.Fatal("the request goes on")
			}
			if err := <-done; connect.CodeOf(err) != connect.CodeCanceled {
				t.Errorf("%v", err)
			}
		})
	}
}

func TestTheWordsAndTheBuildOfTheLayoutArePartOfTheBuild(t *testing.T) {
	s := newStand(10, 10, `[]`)
	base := options(t, s)
	builds := map[string]bool{}
	for _, change := range []func(*scanblocks.Options){
		func(*scanblocks.Options) {},
		func(o *scanblocks.Options) { o.TextWords = "Read:" },
		func(o *scanblocks.Options) { o.TableWords = "Read:" },
		func(o *scanblocks.Options) { o.FormulaWords = "Read:" },
		func(o *scanblocks.Options) { o.Layout.Build = "b2" },
	} {
		o := base
		change(&o)
		caps, err := serve(t, o).Capabilities(t.Context(), connect.NewRequest(&convertv1alpha1.CapabilitiesRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		builds[caps.Msg.GetBuild()] = true
	}
	if len(builds) != 5 {
		t.Errorf("builds %v", builds)
	}
	for name, change := range map[string]func(*scanblocks.Options){
		"no layout build": func(o *scanblocks.Options) { o.Layout.Build = "" },
		"a hosted layout": func(o *scanblocks.Options) { o.Layout.Reach = model.ReachHosted },
		"no layout reach": func(o *scanblocks.Options) { o.Layout.Reach = 0 },
	} {
		o := base
		change(&o)
		if _, err := scanblocks.New(o); err == nil {
			t.Errorf("%s: started", name)
		}
	}
}
