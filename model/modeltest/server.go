// Package modeltest is test support for every driver that asks a model: a stand-in for the service, an HTTP server that speaks the
// shape of the real one, remembers what it got and does what a marker in the material tells it to. It calls no model and needs no
// network beyond the loopback. It is for tests only.
package modeltest

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Behaviour is what the stand-in does with one request.
type Behaviour string

// The behaviours. A request with no marker gets [OK].
const (
	OK           Behaviour = "ok"            // ends normally, with the content of the mark
	Reasoned     Behaviour = "reasoned"      // as OK, and 7 of the output tokens were thinking
	NoUsage      Behaviour = "no-usage"      // as OK, and counts no tokens
	Cut          Behaviour = "cut"           // the token limit ends the content
	CutThinking  Behaviour = "cut-thinking"  // the token limit ends it with thinking and no content
	Filtered     Behaviour = "filtered"      // a filter of the service stops it
	Refused      Behaviour = "refused"       // the model refuses
	UnknownStop  Behaviour = "unknown-stop"  // ends for a reason no driver knows
	Busy         Behaviour = "429"           // too many requests
	BusyRetry    Behaviour = "429-retry"     // too many requests, with Retry-After: 7
	NoKey        Behaviour = "401"           // the credential is refused
	Forbidden    Behaviour = "403"           // the account may not
	NoModel      Behaviour = "404"           // no such model for this account
	NotSupported Behaviour = "501"           // the server does not do this, as llama.cpp says without the flag for it
	TooLong      Behaviour = "400-context"   // the input does not fit the context, as llama.cpp says it
	TooLongNamed Behaviour = "400-param"     // the same, as vLLM says it: only the parameter names the input
	TooLarge     Behaviour = "413"           // the request is too large
	Broken       Behaviour = "500"           // the server fails
	Loading      Behaviour = "503"           // the model is still loading
	BadGateway   Behaviour = "502"           // a gateway in front of the server cannot reach it
	NoAnswer     Behaviour = "504"           // a gateway in front of the server got no answer in time
	Rejected     Behaviour = "400"           // the server does not take the request, and names no cause a driver knows
	Dies         Behaviour = "dies"          // takes the request and closes the connection with no answer
	BrokenOff    Behaviour = "broken-off"    // starts an answer of 200 and closes the connection in the middle of it
	Stall        Behaviour = "stall"         // never answers
	Garbage      Behaviour = "garbage"       // 200 with something that is no answer
	Redirect     Behaviour = "redirect"      // sends the caller to another path
	RepeatLetter Behaviour = "repeat-letter" // ends normally, with as many letters as the content of the mark says
	Oversized    Behaviour = "oversized"     // as OK, after as many bytes of space as the content of the mark says
	Loops        Behaviour = "loops"         // writes the content of the mark and then the line [LoopLine] until its limit, or until the caller goes away
)

// LoopLine is what [Loops] repeats: LoopMost times when nobody stops it.
const (
	LoopLine = "the same line again\n"
	LoopMost = 20_000
)

// RetryAfterSeconds is what [BusyRetry] names.
const RetryAfterSeconds = 7

// The token counts of an answer.
const (
	InputTokens     = 100
	OutputTokens    = 20
	ReasoningTokens = 7
)

var marks atomic.Uint64

// Mark is a word to put into a text of the material: the request then gets this behaviour, with content as the text of the answer
// ("" is a default). Each mark is different, so that the requests of one mark can be counted.
func Mark(b Behaviour, content string) string {
	return fmt.Sprintf("[[standin %s %d %s]]", b, marks.Add(1), base64.StdEncoding.EncodeToString([]byte(content)))
}

var markPattern = regexp.MustCompile(`\[\[standin ([a-z0-9-]+) [0-9]+ ([A-Za-z0-9+/=]*)\]\]`)

// Part is one piece of material as the service got it: a text, or a picture.
type Part struct {
	Text      string
	MediaType string
	Data      []byte
}

// Seen is one request as the service got it, in terms that hold for every shape.
type Seen struct {
	Shape         string
	Authorization string
	Model         string
	System        []string // the system messages
	Parts         []Part   // the material, in order; the inputs of an embedding, the candidates of a re-ranking
	Question      string   // of a re-ranking
	Schema        string   // the schema asked for, or ""
	MaxTokens     uint64
	Tools         bool // the request offers tools
	Stream        bool // the answer was asked for in pieces, with the count of the tokens
	Body          []byte

	closed chan struct{}
}

// Closed is closed when the caller of a request that stalls or loops went away.
func (s *Seen) Closed() <-chan struct{} { return s.closed }

// reply is what a shape writes.
type reply struct {
	behaviour Behaviour
	content   string
	echo      string // text of the request, which a hostile or careless server puts into its error messages
	question  string
	parts     []Part
	stream    bool
}

// shape is the way one kind of service speaks. A second kind (Bedrock) is another one.
type shape interface {
	decode(r *http.Request, body []byte) (*Seen, error)
	write(w http.ResponseWriter, r reply)
}

// Server is the stand-in.
type Server struct {
	// BatchBytes is the most bytes of an input of an embedding, or of a question with a candidate; more is refused as the llama.cpp
	// server refuses it. 0 is no limit. Set it before the first request.
	BatchBytes int
	// NoVision is a server started with no picture file: /props says so, and a picture fails. Set it before the first request,
	// or between a [Server.Restart] and the next.
	NoVision bool

	shapes map[string]shape // by path

	mu         sync.Mutex
	starts     int // how often it was started again
	asked      int // the reads of /props
	seen       []*Seen
	redirected int
	malformed  []string
	done       chan struct{}
}

// New makes a stand-in.
func New() *Server {
	s := &Server{done: make(chan struct{})}
	s.shapes = map[string]shape{
		"/v1/chat/completions": openAI{},
		"/v1/embeddings":       texts{s: s},
		"/v1/rerank":           texts{s: s, rerank: true},
		"/tokenize":            tokenize{},
		"/embeddings":          native{s: s},
	}
	return s
}

// Listen serves the stand-in on addr, which must be a loopback address ("127.0.0.1:0" picks a port), and returns the base address
// of a driver and the function that stops it.
func (s *Server) Listen(addr string) (string, func(), error) {
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return "", nil, err
	}
	if a, ok := l.Addr().(*net.TCPAddr); !ok || !a.IP.IsLoopback() {
		_ = l.Close()
		return "", nil, fmt.Errorf("standin: %s is not a loopback address", addr)
	}
	return "http://" + l.Addr().String(), s.Serve(l), nil
}

// Serve serves the stand-in on l and returns the function that stops it. Stop it once.
func (s *Server) Serve(l net.Listener) func() {
	srv := &http.Server{Handler: s, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(l) }()
	return func() {
		close(s.done)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if srv.Shutdown(ctx) != nil {
			_ = srv.Close()
		}
	}
}

// Count is how many requests for an answer arrived.
func (s *Server) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.seen)
}

// Since are the requests after the first n.
func (s *Server) Since(n int) []*Seen {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*Seen(nil), s.seen[n:]...)
}

// Redirected is how many times a redirect was followed.
func (s *Server) Redirected() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.redirected
}

// Malformed says what was wrong with requests the stand-in could not read, each once.
func (s *Server) Malformed() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.malformed...)
}

const redirectedPath = "/redirected"

// ServeHTTP answers one request.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == redirectedPath {
		s.mu.Lock()
		s.redirected++
		s.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		return
	}
	if r.URL.Path == "/props" {
		s.props(w, r)
		return
	}
	sh, ok := s.shapes[r.URL.Path]
	if !ok {
		s.note("another path")
		w.WriteHeader(http.StatusNotFound)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 128<<20))
	if err != nil || r.Method != http.MethodPost {
		s.note("not a whole POST")
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	seen, err := sh.decode(r, body)
	if err != nil {
		s.note(err.Error())
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	seen.Authorization, seen.Body, seen.closed = r.Header.Get("Authorization"), body, make(chan struct{})

	rep := reply{behaviour: OK, content: "a stand-in answer"}
	var material []string
	for _, p := range seen.Parts {
		material = append(material, p.Text)
		if m := markPattern.FindStringSubmatch(p.Text); m != nil {
			rep.behaviour = Behaviour(m[1])
			if c, err := base64.StdEncoding.DecodeString(m[2]); err == nil && len(c) > 0 {
				rep.content = string(c)
			}
		}
	}
	rep.echo = strings.Join(append(material, seen.System...), " ") + " " + seen.Schema + seen.Question
	rep.question, rep.parts, rep.stream = seen.Question, seen.Parts, seen.Stream

	s.mu.Lock()
	s.seen = append(s.seen, seen)
	s.mu.Unlock()

	switch rep.behaviour {
	case Stall:
		select {
		case <-r.Context().Done():
			close(seen.closed)
		case <-s.done:
		case <-time.After(time.Minute):
		}
		return
	case Dies, BrokenOff:
		die(w, rep.behaviour == BrokenOff, rep.stream)
		return
	case Loops:
		if !rep.stream {
			rep.behaviour, rep.content = Cut, rep.content+strings.Repeat(LoopLine, 1000)
			break
		}
		if loop(r.Context(), w, rep.content) {
			close(seen.closed)
		}
		return
	case Redirect:
		http.Redirect(w, r, redirectedPath, http.StatusTemporaryRedirect)
		return
	case Garbage:
		w.Header().Set("Content-Type", "text/html")
		_, _ = io.WriteString(w, "<html>"+rep.echo+"</html>") //nolint:gosec // a careless server on purpose, for tests
		return
	case RepeatLetter:
		n, _ := strconv.Atoi(rep.content)
		rep.behaviour, rep.content = OK, strings.Repeat("a", min(max(n, 1), 8<<20))
	case Oversized:
		n, _ := strconv.Atoi(rep.content)
		rep.behaviour, rep.content = OK, "a stand-in answer"
		w = &padded{ResponseWriter: w, left: min(max(n, 0), 64<<20)}
	}
	sh.write(w, rep)
}

// die closes the connection, after the start of an answer when half is set: what a caller sees of a server that died.
func die(w http.ResponseWriter, half, stream bool) {
	c, buf, err := http.NewResponseController(w).Hijack()
	if err != nil {
		panic(http.ErrAbortHandler)
	}
	switch {
	case half && stream:
		_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nContent-Length: 1000\r\n\r\n" +
			`data: {"choices":[{"index":0,"finish_reason":null,"delta":{"content":"half"}}]}` + "\n\n")
		_ = buf.Flush()
	case half:
		_, _ = buf.WriteString("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 1000\r\n\r\n{\"choices\":[")
		_ = buf.Flush()
	}
	_ = c.Close()
}

// padded puts white space, which JSON allows, before the first bytes of the body: a whole and good answer that is too large.
type padded struct {
	http.ResponseWriter
	left int
}

func (p *padded) Write(b []byte) (int, error) {
	space := []byte(strings.Repeat(" ", min(p.left, 64<<10)))
	for p.left > 0 {
		n, err := p.ResponseWriter.Write(space[:min(p.left, len(space))])
		p.left -= n
		if err != nil {
			return 0, err
		}
	}
	return p.ResponseWriter.Write(b)
}

func (s *Server) note(what string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.malformed = append(s.malformed, what)
}

// statuses are the behaviours that are an HTTP error, with the type the error names.
var statuses = map[Behaviour]struct {
	code int
	kind string
}{
	Busy:         {http.StatusTooManyRequests, "rate_limit_error"},
	BusyRetry:    {http.StatusTooManyRequests, "rate_limit_error"},
	NoKey:        {http.StatusUnauthorized, "authentication_error"},
	Forbidden:    {http.StatusForbidden, "permission_error"},
	NoModel:      {http.StatusNotFound, "not_found_error"},
	TooLong:      {http.StatusBadRequest, "exceed_context_size_error"},
	TooLongNamed: {http.StatusBadRequest, "BadRequestError"},
	TooLarge:     {http.StatusRequestEntityTooLarge, "invalid_request_error"},
	Broken:       {http.StatusInternalServerError, "server_error"},
	Loading:      {http.StatusServiceUnavailable, "unavailable_error"},
	BadGateway:   {http.StatusBadGateway, "server_error"},
	NoAnswer:     {http.StatusGatewayTimeout, "server_error"},
	Rejected:     {http.StatusBadRequest, "invalid_request_error"},
	NotSupported: {http.StatusNotImplemented, "not_supported_error"},
}

func writeStatus(w http.ResponseWriter, r reply) bool {
	st, ok := statuses[r.behaviour]
	if !ok {
		return false
	}
	if r.behaviour == BusyRetry {
		w.Header().Set("Retry-After", strconv.Itoa(RetryAfterSeconds))
	}
	e := map[string]any{"code": st.code, "type": st.kind, "message": "refused: " + r.echo}
	switch r.behaviour {
	case TooLong: // the further fields of llama.cpp (build b13709, measured)
		e["n_prompt_tokens"], e["n_ctx"] = 9010, 4096
	case TooLongNamed: // the fields of vLLM (read from its source, not measured)
		e["param"] = "input_tokens"
	}
	writeJSON(w, st.code, map[string]any{"error": e})
	return true
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
