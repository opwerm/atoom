package s3_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"atoom.id/largefile"
	largefilev1alpha1 "atoom.id/largefile/gen/atoom/largefile/v1alpha1"
	"atoom.id/largefile/s3"
)

// parted is a file of three pieces, the last one short.
func parted() (data []byte, s largefile.Sums) {
	data = make([]byte, 2*s3.PartMin+4321)
	for i := range data {
		data[i] = byte(i ^ i>>9 ^ i>>18) //nolint:gosec // any byte of it
	}
	h := largefile.NewHasher(s3.PartMin)
	_, _ = h.Write(data)
	return data, h.Sum()
}

func sendPieces(c largefile.Client, data []byte, s largefile.Sums, token *[]byte) (bool, error) {
	return largefile.PutPieces(context.Background(), c, "d/a", s, bytes.NewReader(data), largefile.PiecesOptions{
		Token: *token, Begun: func(_ context.Context, t []byte) error { *token = t; return nil },
	})
}

// sent is a request of the driver, as the proxy saw it: the calls of a multipart upload.
type sent struct {
	call   string
	header http.Header
}

// watch records the calls of an upload in parts; answer, when set, may answer one itself.
func (r *rig) watch(answer func(call string, w http.ResponseWriter, req *http.Request) bool) func() []sent {
	var all []sent
	r.set(func(w http.ResponseWriter, req *http.Request) bool {
		q := req.URL.Query()
		var call string
		switch {
		case req.Method == http.MethodPost && q.Has("uploads"):
			call = "create"
		case req.Method == http.MethodPut && q.Has("uploadId"):
			call = "part " + q.Get("partNumber")
		case req.Method == http.MethodGet && q.Has("uploadId"):
			call = "list"
		case req.Method == http.MethodPost && q.Has("uploadId"):
			call = "complete"
		case req.Method == http.MethodDelete && q.Has("uploadId"):
			call = "abort"
		default:
			return false
		}
		r.mu.Lock()
		all = append(all, sent{call, req.Header.Clone()})
		r.mu.Unlock()
		return answer != nil && answer(call, w, req)
	})
	return func() []sent {
		r.mu.Lock()
		defer r.mu.Unlock()
		return slices.Clone(all)
	}
}

func callsOf(all []sent) (out []string) {
	for _, s := range all {
		out = append(out, s.call)
	}
	return out
}

func s3Error(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = w.Write([]byte("<Error><Code>" + code + "</Code><Message>x</Message></Error>"))
}

// What goes to S3: each part with its SHA-256 and a plain body, the completion with the condition, the size of the object and the
// checksum of each part.
func TestThePartsOfAnUpload(t *testing.T) {
	r := start(t)
	_, c := driver(t, s3.Options{S3: r.client, Bucket: bucket, SSEKMSKeyID: "key-1"})
	seen := r.watch(nil)
	data, s := parted()
	var token []byte
	whole, err := sendPieces(c, data, s, &token)
	if err != nil || whole {
		t.Fatalf("put in pieces: whole %v, %v", whole, err)
	}
	all := seen()
	if got, want := callsOf(all), []string{"create", "part 1", "part 2", "part 3", "list", "complete"}; !slices.Equal(got, want) {
		t.Fatalf("the calls: %v, want %v", got, want)
	}
	if h := all[0].header; h.Get("X-Amz-Checksum-Algorithm") != "SHA256" || h.Get("X-Amz-Server-Side-Encryption") != "aws:kms" ||
		h.Get("X-Amz-Server-Side-Encryption-Aws-Kms-Key-Id") != "key-1" {
		t.Errorf("create: %v", h)
	}
	for i, p := range all[1:4] {
		sum := s.Pieces[i]
		if p.header.Get("X-Amz-Checksum-Sha256") != base64.StdEncoding.EncodeToString(sum[:]) ||
			p.header.Get("X-Amz-Content-Sha256") != "UNSIGNED-PAYLOAD" {
			t.Errorf("part %d: %v", i+1, p.header)
		}
	}
	if h := all[5].header; h.Get("If-None-Match") != "*" || h.Get("X-Amz-Mp-Object-Size") != "10490081" {
		t.Errorf("complete: %v", h)
	}
	st, err := c.Stat(context.Background(), connect.NewRequest(&largefilev1alpha1.StatRequest{Path: "d/a"}))
	if err != nil || len(st.Msg.GetSha256()) != 0 {
		t.Errorf("stat says a hash of the whole that S3 does not have: %x, %v", st.Msg.GetSha256(), err)
	}
}

// A break in the middle: the next try asks for the parts, over several pages of the listing, and sends only the missing one.
func TestAnUploadGoesOnFromTheListedParts(t *testing.T) {
	r := start(t)
	_, c := driver(t, s3.Options{S3: r.client, Bucket: bucket, Logger: slog.New(slog.DiscardHandler)})
	data, s := parted()
	var token []byte
	r.watch(func(call string, w http.ResponseWriter, _ *http.Request) bool {
		if call != "part 3" {
			return false
		}
		s3Error(w, http.StatusInternalServerError, "InternalError")
		return true
	})
	if _, err := sendPieces(c, data, s, &token); !largefile.Refused(err, "engine") {
		t.Fatalf("a part that failed: %v", err)
	}
	seen := r.watch(nil)
	r.pageOfOne(t)
	if _, err := sendPieces(c, data, s, &token); err != nil {
		t.Fatal(err)
	}
	if got, want := callsOf(seen()), []string{"list", "list", "part 3", "list", "list", "list", "complete"}; !slices.Equal(got, want) {
		t.Errorf("the calls: %v, want %v", got, want)
	}
	body, _, err := largefile.Open(context.Background(), c, "d/a", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = body.Close() }()
	got := &bytes.Buffer{}
	if _, err := got.ReadFrom(body); err != nil || !bytes.Equal(got.Bytes(), data) {
		t.Errorf("the file is not the one: %v", err)
	}
}

// pageOfOne answers every listing of parts with one part a page.
func (r *rig) pageOfOne(t *testing.T) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	watch := r.answer
	r.answer = func(w http.ResponseWriter, req *http.Request) bool {
		if req.Method == http.MethodGet && req.URL.Query().Has("uploadId") {
			q := req.URL.Query()
			q.Set("max-parts", "1")
			req.URL.RawQuery = q.Encode()
		}
		return watch(w, req)
	}
}

// How S3 refuses or fails a completion, and what the caller is told. No file appears that was not said.
func TestACompletionThatFails(t *testing.T) {
	data, s := parted()
	for name, c := range map[string]struct {
		status int
		code   string
		reason string
		abort  bool
	}{
		"the name was taken meanwhile": {http.StatusPreconditionFailed, "PreconditionFailed", "taken", false},
		"another write is in flight":   {http.StatusConflict, "ConditionalRequestConflict", "absent", true},
		"the upload is gone":           {http.StatusNotFound, "NoSuchUpload", "absent", false},
		"a failure":                    {http.StatusInternalServerError, "InternalError", "engine", false},
		"a lost right":                 {http.StatusForbidden, "AccessDenied", "rule", false},
		"taken, inside a 200":          {http.StatusOK, "PreconditionFailed", "taken", false},
		"in flight, inside a 200":      {http.StatusOK, "ConditionalRequestConflict", "absent", true},
		"gone, inside a 200":           {http.StatusOK, "NoSuchUpload", "absent", false},
		"a part that is not there":     {http.StatusBadRequest, "InvalidPart", "absent", true},
		"parts out of order":           {http.StatusBadRequest, "InvalidPartOrder", "absent", true},
		"a part that is too small":     {http.StatusBadRequest, "EntityTooSmall", "absent", true},
		"an operation that was ended":  {http.StatusConflict, "OperationAborted", "engine", false},
		"a 412 without a code":         {http.StatusPreconditionFailed, "", "taken", false},
	} {
		t.Run(name, func(t *testing.T) {
			r := start(t)
			_, client := driver(t, s3.Options{S3: r.client, Bucket: bucket, Logger: slog.New(slog.DiscardHandler)})
			seen := r.watch(func(call string, w http.ResponseWriter, _ *http.Request) bool {
				if call != "complete" {
					return false
				}
				s3Error(w, c.status, c.code)
				return true
			})
			var token []byte
			_, err := sendPieces(client, data, s, &token)
			if !largefile.Refused(err, c.reason) {
				t.Fatalf("%v, want %s", err, c.reason)
			}
			got := callsOf(seen())
			if n := len(slices.DeleteFunc(slices.Clone(got), func(s string) bool { return s != "complete" })); n != 1 {
				t.Errorf("%d completions, want one attempt", n)
			}
			if aborted := slices.Contains(got, "abort"); aborted != c.abort {
				t.Errorf("aborted %v, want %v: %v", aborted, c.abort, got)
			}
			noValue(t, err.Error())
			if keys := r.keys(t); len(keys) != 0 {
				t.Errorf("there is a file: %v", keys)
			}
		})
	}
}

// The answer to a completion is lost after S3 made the object: the next try hears that the name is taken.
func TestACompletionWithoutAnAnswer(t *testing.T) {
	r := start(t)
	_, c := driver(t, s3.Options{S3: r.client, Bucket: bucket, Logger: slog.New(slog.DiscardHandler)})
	r.watch(func(call string, w http.ResponseWriter, req *http.Request) bool {
		if call != "complete" {
			return false
		}
		r.store.ServeHTTP(httptest.NewRecorder(), req)
		s3Error(w, http.StatusInternalServerError, "InternalError")
		return true
	})
	data, s := parted()
	var token []byte
	if _, err := sendPieces(c, data, s, &token); !largefile.Refused(err, "engine") {
		t.Fatal(err)
	}
	r.watch(nil)
	if _, err := sendPieces(c, data, s, &token); !largefile.Refused(err, "taken") {
		t.Errorf("the next try: %v", err)
	}
}

// A part whose bytes S3 refuses is digest, and a part that S3 holds with another hash than the sender's is sent again.
func TestAPartThatS3Refuses(t *testing.T) {
	r := start(t)
	_, c := driver(t, s3.Options{S3: r.client, Bucket: bucket, Logger: slog.New(slog.DiscardHandler)})
	data, s := parted()
	r.watch(func(call string, w http.ResponseWriter, _ *http.Request) bool {
		if !strings.HasPrefix(call, "part ") {
			return false
		}
		s3Error(w, http.StatusBadRequest, "BadDigest")
		return true
	})
	var token []byte
	if _, err := sendPieces(c, data, s, &token); !largefile.Refused(err, "digest") {
		t.Errorf("%v", err)
	}
}

// A client that has no calls for parts serves no upload in pieces.
func TestAClientWithoutParts(t *testing.T) {
	r := start(t)
	_, c := driver(t, s3.Options{S3: onlyAPI{r.client}, Bucket: bucket})
	caps, err := c.Capabilities(context.Background(), connect.NewRequest(&largefilev1alpha1.CapabilitiesRequest{}))
	if err != nil || caps.Msg.GetMaxPieces() != 0 || caps.Msg.GetResume() {
		t.Fatalf("%v, %v", caps.Msg, err)
	}
	sum := sha256.Sum256([]byte("x"))
	_, err = c.Begin(context.Background(), connect.NewRequest(&largefilev1alpha1.BeginRequest{Path: "a", Size: 1, Sha256: sum[:], PieceBytes: s3.PartMin}))
	if connect.CodeOf(err) != connect.CodeUnimplemented {
		t.Errorf("%v", err)
	}
}

type onlyAPI struct{ s3.API }
