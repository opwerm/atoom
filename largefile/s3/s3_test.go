package s3_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/metrics"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"atoom.id/largefile"
	"atoom.id/largefile/conformance"
	largefilev1alpha1 "atoom.id/largefile/gen/atoom/largefile/v1alpha1"
	"atoom.id/largefile/s3"
)

// The tests run the driver through the real AWS SDK client against the in-memory S3 of the blob driver's tests, run as a process,
// behind a proxy that records the requests and can answer one itself. Nothing here reaches AWS.

const bucket = "kit"

var server string // the path of the s3server binary

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "largefile-s3")
	if err != nil {
		panic(err)
	}
	server = filepath.Join(dir, "s3server")
	build := exec.Command("go", "build", "-o", server, "./internal/s3fake/cmd/s3server") //nolint:gosec // a fixed command
	build.Dir = "../../blob/s3"
	build.Stderr = os.Stderr
	code := 1
	if err := build.Run(); err == nil {
		code = m.Run()
	}
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

type rig struct {
	client *awss3.Client
	mu     sync.Mutex
	puts   []http.Header
	// answer, when set, answers a request in place of the store: false lets it through.
	answer func(w http.ResponseWriter, r *http.Request) bool
	// store passes a request on to the store.
	store http.Handler
}

// start runs a store, with the flags of s3server given.
func start(t *testing.T, flags ...string) *rig {
	t.Helper()
	urlFile := filepath.Join(t.TempDir(), "url")
	cmd := exec.Command(server, append([]string{"--url-file", urlFile, "--bucket", bucket}, flags...)...) //nolint:gosec // the binary built above
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	var target *url.URL
	for end := time.Now().Add(10 * time.Second); target == nil; time.Sleep(10 * time.Millisecond) {
		if b, err := os.ReadFile(urlFile); err == nil && strings.HasSuffix(string(b), "\n") { //nolint:gosec // the file above
			if target, err = url.Parse(strings.TrimSpace(string(b))); err != nil {
				t.Fatal(err)
			}
		}
		if time.Now().After(end) {
			t.Fatal("the S3 fake did not start")
		}
	}
	r := &rig{}
	proxy := &httputil.ReverseProxy{
		Rewrite:      func(p *httputil.ProxyRequest) { p.SetURL(target) },
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) { w.WriteHeader(http.StatusBadGateway) },
		ErrorLog:     slog.NewLogLogger(slog.DiscardHandler, slog.LevelError),
	}
	r.store = proxy
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		if req.Method == http.MethodPut {
			r.puts = append(r.puts, req.Header.Clone())
		}
		answer := r.answer
		r.mu.Unlock()
		if answer != nil && answer(w, req) {
			return
		}
		proxy.ServeHTTP(w, req)
	}))
	t.Cleanup(front.Close)
	r.client = awss3.New(awss3.Options{
		Region: "us-east-1", BaseEndpoint: aws.String(front.URL),
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: "test", SecretAccessKey: "test"}, nil
		}),
	}, s3.ClientOptions(true))
	return r
}

func (r *rig) set(answer func(w http.ResponseWriter, req *http.Request) bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.answer, r.puts = answer, nil
}

func (r *rig) seen() []http.Header {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.puts)
}

func (r *rig) keys(t *testing.T) (keys []string) {
	t.Helper()
	out, err := r.client.ListObjectsV2(context.Background(), &awss3.ListObjectsV2Input{Bucket: aws.String(bucket)})
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range out.Contents {
		keys = append(keys, aws.ToString(o.Key))
	}
	return keys
}

func driver(t *testing.T, o s3.Options) (*s3.Driver, largefile.Client) {
	t.Helper()
	d, err := s3.New(o)
	if err != nil {
		t.Fatal(err)
	}
	c, stop := conformance.InProcess(d.Handler())
	t.Cleanup(stop)
	return d, c
}

func fileOf(path string, b []byte) largefile.File {
	return largefile.File{Path: path, Size: int64(len(b)), SHA256: sha256.Sum256(b)}
}

func put(c largefile.Client, path string, b []byte) error {
	return largefile.Put(context.Background(), c, fileOf(path, b), bytes.NewReader(b))
}

func stat(c largefile.Client, path string) (*largefilev1alpha1.StatResponse, error) {
	res, err := c.Stat(context.Background(), connect.NewRequest(&largefilev1alpha1.StatRequest{Path: path}))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

func TestConformance(t *testing.T) {
	r := start(t)
	for name, prefix := range map[string]string{"the bucket": "", "a prefix": "files/of one/"} {
		_, c := driver(t, s3.Options{S3: r.client, Bucket: bucket, Prefix: prefix})
		for _, res := range conformance.Run(context.Background(), c, conformance.Options{}) {
			if res.Err != nil {
				t.Errorf("%s: %s: %v", name, res.Name, res.Err)
			}
		}
	}
}

// TestOneRequest looks at what goes to S3: the condition, the hash that S3 checks, a plain body, one attempt.
func TestOneRequest(t *testing.T) {
	r := start(t)
	d, c := driver(t, s3.Options{S3: r.client, Bucket: bucket, Prefix: "p/", SSEKMSKeyID: "alias/test"})
	body := bytes.Repeat([]byte("x"), 3*largefile.ChunkBytes)
	if err := put(c, "a", body); err != nil {
		t.Fatal(err)
	}
	puts := r.seen()
	if len(puts) != 1 {
		t.Fatalf("%d PutObject", len(puts))
	}
	sum := sha256.Sum256(body)
	for name, want := range map[string]string{
		"If-None-Match":                               "*",
		"X-Amz-Checksum-Sha256":                       base64.StdEncoding.EncodeToString(sum[:]),
		"X-Amz-Content-Sha256":                        "UNSIGNED-PAYLOAD",
		"Content-Encoding":                            "",
		"Content-Length":                              fmt.Sprint(len(body)),
		"X-Amz-Server-Side-Encryption":                "aws:kms",
		"X-Amz-Server-Side-Encryption-Aws-Kms-Key-Id": "alias/test",
	} {
		if got := puts[0].Get(name); got != want {
			t.Errorf("%s is %q; want %q", name, got, want)
		}
	}
	if keys := r.keys(t); !slices.Equal(keys, []string{"p/a"}) {
		t.Errorf("keys: %v", keys)
	}
	st, err := stat(c, "a")
	if err != nil || !bytes.Equal(st.GetSha256(), sum[:]) || st.GetSize() != uint64(len(body)) || st.GetTimeMs() == 0 {
		t.Errorf("stat: %v, %v", st, err)
	}
	// S3 checks the hash itself: a driver called with bytes that do not have it writes nothing.
	f := fileOf("wrong", body)
	f.SHA256[0]++
	if err := d.Create(context.Background(), f, bytes.NewReader(body)); !errors.Is(err, largefile.ErrDigest) {
		t.Errorf("a wrong hash: %v", err)
	}
	if keys := r.keys(t); !slices.Equal(keys, []string{"p/a"}) {
		t.Errorf("keys: %v", keys)
	}
}

// blind is a client whose HeadObject does not see what is there: only the condition of the PutObject is left.
type blind struct{ s3.API }

func (blind) HeadObject(context.Context, *awss3.HeadObjectInput, ...func(*awss3.Options)) (*awss3.HeadObjectOutput, error) {
	return nil, &types.NotFound{}
}

func TestTheConditionDecides(t *testing.T) {
	r := start(t)
	_, c := driver(t, s3.Options{S3: blind{r.client}, Bucket: bucket})
	if err := put(c, "a", []byte("first")); err != nil {
		t.Fatal(err)
	}
	for _, b := range [][]byte{[]byte("second"), nil} {
		if err := put(c, "a", b); !largefile.Refused(err, "taken") {
			t.Errorf("a second writer: %v", err)
		}
	}
	out, err := r.client.GetObject(context.Background(), &awss3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String("a")})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = out.Body.Close() }()
	if got, err := io.ReadAll(out.Body); err != nil || string(got) != "first" {
		t.Errorf("the object: %q, %v", got, err)
	}
}

func TestNothingIsLeft(t *testing.T) {
	r := start(t)
	_, c := driver(t, s3.Options{S3: r.client, Bucket: bucket, Logger: slog.New(slog.DiscardHandler)})
	d := bytes.Repeat([]byte("x"), 3*largefile.ChunkBytes)
	broke := errors.New("broke")
	for name, src := range map[string]io.Reader{
		"short":  bytes.NewReader(d[:len(d)-1]),
		"long":   io.MultiReader(bytes.NewReader(d), strings.NewReader("y")),
		"other":  bytes.NewReader(bytes.Repeat([]byte("y"), len(d))),
		"broken": io.MultiReader(bytes.NewReader(d[:len(d)/2]), errReader{broke}),
		"at end": io.MultiReader(bytes.NewReader(d), errReader{broke}),
	} {
		if err := largefile.Put(context.Background(), c, fileOf(name, d), src); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	time.Sleep(500 * time.Millisecond) // what S3 does after the caller has gone
	if keys := r.keys(t); len(keys) != 0 {
		t.Errorf("keys: %v", keys)
	}
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

// TestAStoreThatFails: a failure of S3 is never taken, absent or an empty listing, one attempt is made, and no answer or log line
// says a key, a bucket or what S3 said.
func TestAStoreThatFails(t *testing.T) {
	r := start(t)
	var logs syncBuffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	_, c := driver(t, s3.Options{S3: r.client, Bucket: bucket, Logger: log})
	said := func(status int, code string) func(http.ResponseWriter, *http.Request) bool {
		return func(w http.ResponseWriter, _ *http.Request) bool {
			w.WriteHeader(status)
			_, _ = fmt.Fprintf(w, "<Error><Code>%s</Code><Message>secret-backend-text</Message></Error>", code)
			return true
		}
	}
	for _, g := range []struct {
		status       int
		code, reason string
	}{
		{409, "ConditionalRequestConflict", "engine"},
		{500, "InternalError", "engine"},
		{503, "SlowDown", "engine"},
		{403, "AccessDenied", "rule"},
	} {
		only := said(g.status, g.code)
		r.set(func(w http.ResponseWriter, req *http.Request) bool {
			return req.Method == http.MethodPut && only(w, req)
		})
		err := put(c, "secret-name", []byte("x"))
		if !largefile.Refused(err, g.reason) {
			t.Errorf("%d: %v; want %s", g.status, err, g.reason)
		}
		if n := len(r.seen()); n != 1 {
			t.Errorf("%d: %d attempts", g.status, n)
		}
		noValue(t, err.Error())
	}
	r.set(nil)

	// A bucket that is not there is not an empty store.
	_, wrong := driver(t, s3.Options{S3: r.client, Bucket: "secret-bucket", Logger: log})
	_, err := stat(wrong, "secret-name")
	if !largefile.Refused(err, "engine") {
		t.Errorf("stat: %v", err)
	}
	if _, _, err := largefile.Open(context.Background(), wrong, "secret-name", 0, 0); !largefile.Refused(err, "engine") {
		t.Errorf("read: %v", err)
	}
	if _, err := wrong.List(context.Background(), connect.NewRequest(&largefilev1alpha1.ListRequest{})); !largefile.Refused(err, "engine") {
		t.Errorf("list: %v", err)
	}
	if !strings.Contains(logs.String(), "PutObject status 409 ConditionalRequestConflict") {
		t.Errorf("the log: %s", logs.String())
	}
	noValue(t, logs.String())
}

func noValue(t *testing.T, text string) {
	t.Helper()
	for _, v := range []string{"secret-name", "secret-bucket", "secret-backend-text", "127.0.0.1"} {
		if strings.Contains(text, v) {
			t.Errorf("%q is in: %s", v, text)
		}
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// TestOneChunkInMemory sends and reads a file 32 times the largest message, and watches the heap of the driver and its caller (the
// store is another process).
func TestOneChunkInMemory(t *testing.T) {
	const size = 32 * largefile.ReadMaxBytes // 128 MiB
	const most = 32 << 20                    // what the live heap may grow by: a few chunks of the driver and its caller
	r := start(t)
	_, c := driver(t, s3.Options{S3: r.client, Bucket: bucket})
	h := sha256.New()
	_, _ = io.Copy(h, &zeros{size})
	f := largefile.File{Path: "big", Size: size, SHA256: [32]byte(h.Sum(nil))}

	mem := watchHeap()
	ctx := context.Background()
	if err := largefile.Put(ctx, c, f, mem.reader(&zeros{size})); err != nil {
		t.Fatal(err)
	}
	rd, _, err := largefile.Open(ctx, c, "big", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	n, err := io.Copy(mem.writer(io.Discard), rd)
	_ = rd.Close()
	grown := mem.grown()
	if err != nil || n != size {
		t.Fatalf("read %d: %v", n, err)
	}
	t.Logf("a file of %d MiB: the live heap grew by at most %d MiB", size>>20, grown>>20)
	if grown > most {
		t.Errorf("the live heap grew by %d bytes; want at most %d", grown, most)
	}
}

// liveHeap watches the heap of a run: what is LIVE, which the last collection marked ("/gc/heap/live:bytes"), and not what is
// allocated, which also counts the garbage that is not swept yet and so depends on when the collector gets to run. It makes the
// collections itself: at every heapStep of the bytes that pass through its reader or writer, and on a clock for the parts of a
// run where none pass.
type liveHeap struct {
	mu          sync.Mutex
	start, peak uint64
	done        chan struct{}
	wg          sync.WaitGroup
}

const heapStep = 8 << 20

func watchHeap() *liveHeap {
	h := &liveHeap{done: make(chan struct{})}
	h.start = h.look()
	h.wg.Go(func() {
		for {
			select {
			case <-h.done:
				return
			case <-time.After(100 * time.Millisecond):
				h.look()
			}
		}
	})
	return h
}

// look collects, and reads what that collection marked.
func (h *liveHeap) look() uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	runtime.GC()
	s := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
	metrics.Read(s)
	h.peak = max(h.peak, s[0].Value.Uint64())
	return s[0].Value.Uint64()
}

// grown stops the watch and says by how much the live heap grew at most.
func (h *liveHeap) grown() int64 {
	close(h.done)
	h.wg.Wait()
	return int64(h.peak) - int64(h.start) //nolint:gosec // heap sizes
}

func (h *liveHeap) reader(r io.Reader) io.Reader { return &stepped{h: h, r: r} }

func (h *liveHeap) writer(w io.Writer) io.Writer { return &stepped{h: h, w: w} }

// stepped makes the heap be looked at as the bytes pass.
type stepped struct {
	h *liveHeap
	r io.Reader
	w io.Writer
	n int
}

// pass counts n bytes, and looks at the first of them, at every heapStep and at the end.
func (s *stepped) pass(n int, end bool) {
	before := s.n
	s.n += n
	if end || before == 0 || before/heapStep != s.n/heapStep {
		s.h.look()
	}
}

func (s *stepped) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	s.pass(n, err != nil) // at the end, whoever collects all before it sends holds all of it
	return n, err
}

func (s *stepped) Write(p []byte) (int, error) {
	s.pass(len(p), false) // while the writer's source still holds p, and whatever p is a part of
	return s.w.Write(p)
}

type zeros struct{ left int }

func (z *zeros) Read(p []byte) (int, error) {
	if z.left == 0 {
		return 0, io.EOF
	}
	n := min(len(p), z.left)
	clear(p[:n])
	z.left -= n
	return n, nil
}

func TestSettings(t *testing.T) {
	good := s3.Settings{Bucket: "b", Prefix: "a/b/", UploadIdle: "10s", UploadMax: "1h", DownloadIdle: "1m"}
	if err := good.Check(); err != nil {
		t.Error(err)
	}
	for name, bad := range map[string]s3.Settings{
		"no bucket":        {},
		"a prefix":         {Bucket: "b", Prefix: "a"},
		"a dot prefix":     {Bucket: "b", Prefix: "../"},
		"a duration":       {Bucket: "b", UploadIdle: "soon"},
		"a negative":       {Bucket: "b", UploadMax: "-1s"},
		"over one request": {Bucket: "b", MaxFileBytes: s3.ObjectMax + 1},
		"negative":         {Bucket: "b", MaxFileBytes: -1},
	} {
		if err := bad.Check(); !errors.Is(err, s3.ErrOptions) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
