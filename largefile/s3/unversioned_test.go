package s3_test

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"atoom.id/largefile"
	"atoom.id/largefile/conformance"
	"atoom.id/largefile/s3"
)

const noVersions = "--no-versions"

// misfit is what the log says of the setting in a bucket with versions.
const misfit = "the setting unversioned does not fit the bucket"

// calls records what a store is asked for, and lets every request through answer, when given.
type calls struct {
	mu   sync.Mutex
	seen []string
}

func (c *calls) record(t *testing.T, answer func(http.ResponseWriter, *http.Request) bool) func(http.ResponseWriter, *http.Request) bool {
	return func(w http.ResponseWriter, req *http.Request) bool {
		if req.Header.Get("X-Amz-Bypass-Governance-Retention") != "" {
			t.Error("a delete asked to bypass a lock")
		}
		q := req.URL.Query()
		s := req.Method
		for _, k := range []string{"versions", "versionId", "retention", "legal-hold", "list-type"} {
			if q.Has(k) {
				s += " " + k
			}
		}
		c.mu.Lock()
		c.seen = append(c.seen, s)
		c.mu.Unlock()
		return answer != nil && answer(w, req)
	}
}

func (c *calls) all() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.seen)
}

// deletes is the number of DeleteObject requests that reached the store.
func (c *calls) deletes() (n int) {
	for _, s := range c.all() {
		if strings.HasPrefix(s, "DELETE") {
			n++
		}
	}
	return n
}

func (r *rig) read(t *testing.T, key string) string {
	t.Helper()
	out, err := r.client.GetObject(context.Background(), &awss3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = out.Body.Close() }()
	var b bytes.Buffer
	if _, err := b.ReadFrom(out.Body); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// TestADeleteWithoutVersions: the object is asked for, deleted with no version named, and asked for again. Longer keys stay, an
// absent file is success and no delete is sent for it.
func TestADeleteWithoutVersions(t *testing.T) {
	r := start(t, noVersions)
	_, dc := deleter(t, s3.Options{S3: r.client, Bucket: bucket, Prefix: "p/", Unversioned: true})
	for _, k := range []string{"p/a", "p/a-b", "p/a/b", "a"} {
		r.write(t, k)
	}
	var c calls
	r.set(c.record(t, nil))
	if err := del(dc, "a"); err != nil {
		t.Fatal(err)
	}
	if got, want := c.all(), []string{"HEAD", "DELETE", "HEAD", "GET list-type"}; !slices.Equal(got, want) {
		t.Errorf("calls: %q; want %q", got, want)
	}
	c = calls{}
	r.set(c.record(t, nil))
	if err := del(dc, "a"); err != nil {
		t.Fatal(err)
	}
	if got, want := c.all(), []string{"HEAD", "GET list-type"}; !slices.Equal(got, want) {
		t.Errorf("calls of the delete of an absent file: %q; want %q", got, want)
	}
	r.set(nil)
	if keys, want := r.keys(t), []string{"a", "p/a-b", "p/a/b"}; !slices.Equal(keys, want) {
		t.Errorf("keys: %q; want %q", keys, want)
	}
}

// TestUnversionedSetForABucketWithVersions: nothing is deleted and nothing is hidden.
func TestUnversionedSetForABucketWithVersions(t *testing.T) {
	suspend := func(t *testing.T, r *rig) {
		if _, err := r.client.PutBucketVersioning(context.Background(), &awss3.PutBucketVersioningInput{
			Bucket: aws.String(bucket), VersioningConfiguration: &types.VersioningConfiguration{Status: types.BucketVersioningStatusSuspended},
		}); err != nil {
			t.Fatal(err)
		}
	}
	for name, c := range map[string]struct {
		make   func(*testing.T, *rig)
		hidden bool
	}{
		"with versions":                      {func(t *testing.T, r *rig) { r.versioned(t); r.write(t, "a") }, false},
		"an object from before the versions": {func(t *testing.T, r *rig) { r.write(t, "a"); r.versioned(t) }, false},
		"suspended":                          {func(t *testing.T, r *rig) { r.versioned(t); suspend(t, r); r.write(t, "a") }, false},
		"hidden by a marker":                 {func(t *testing.T, r *rig) { r.versioned(t); r.write(t, "a"); r.hide(t, "a") }, true},
		"suspended, hidden by a marker":      {func(t *testing.T, r *rig) { r.versioned(t); r.write(t, "a"); suspend(t, r); r.hide(t, "a") }, true},
	} {
		t.Run(name, func(t *testing.T) {
			r := start(t)
			var logs syncBuffer
			_, dc := deleter(t, s3.Options{S3: r.client, Bucket: bucket, Unversioned: true, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
			c.make(t, r)
			before := r.all(t)
			var asked calls
			r.set(asked.record(t, nil))
			if err := del(dc, "a"); !largefile.Refused(err, "engine") {
				t.Errorf("delete: %v", err)
			}
			r.set(nil)
			if got := asked.all(); !slices.Equal(got, []string{"HEAD"}) {
				t.Errorf("calls: %q", got)
			}
			if after := r.all(t); !slices.Equal(after, before) {
				t.Errorf("the bucket had %q and has %q", before, after)
			}
			if !c.hidden && r.read(t, "a") != "a" {
				t.Error("the object is not served")
			}
			if !strings.Contains(logs.String(), misfit) {
				t.Errorf("the log: %s", logs.String())
			}
		})
	}
}

// TestNoFallback: a store without versions and no setting: the listing of versions fails, and nothing is deleted.
func TestNoFallback(t *testing.T) {
	r := start(t, noVersions)
	_, dc := deleter(t, s3.Options{S3: r.client, Bucket: bucket, Logger: slog.New(slog.DiscardHandler)})
	r.write(t, "a")
	var c calls
	r.set(c.record(t, nil))
	if err := del(dc, "a"); !largefile.Refused(err, "engine") {
		t.Errorf("delete: %v", err)
	}
	r.set(nil)
	if c.deletes() != 0 || r.read(t, "a") != "a" {
		t.Errorf("calls: %q", c.all())
	}
}

// s3error answers one kind of request with an error of S3.
func s3error(method string, status int, code string) func(http.ResponseWriter, *http.Request) bool {
	return func(w http.ResponseWriter, req *http.Request) bool {
		if req.Method != method || req.URL.Query().Has("list-type") {
			return false
		}
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, "<Error><Code>%s</Code><Message>secret-backend-text</Message></Error>", code)
		return true
	}
}

func TestAnswersWithoutVersions(t *testing.T) {
	// said answers the delete as done, with a header that only a bucket with versions gives.
	said := func(header, value string) func(http.ResponseWriter, *http.Request) bool {
		return func(w http.ResponseWriter, req *http.Request) bool {
			if req.Method != http.MethodDelete {
				return false
			}
			w.Header().Set(header, value)
			w.WriteHeader(http.StatusNoContent)
			return true
		}
	}
	// after answers the HeadObject that follows the delete.
	after := func(status int) func(http.ResponseWriter, *http.Request) bool {
		heads := 0
		return func(w http.ResponseWriter, req *http.Request) bool {
			if req.Method != http.MethodHead {
				return false
			}
			if heads++; heads == 1 {
				return false
			}
			w.WriteHeader(status)
			return true
		}
	}
	for name, c := range map[string]struct {
		answer func(http.ResponseWriter, *http.Request) bool
		reason string
		log    string
		gone   bool
	}{
		"a delete marker":         {said("X-Amz-Delete-Marker", "true"), "engine", misfit, false},
		"a version id":            {said("X-Amz-Version-Id", "null"), "engine", misfit, false},
		"a delete of nothing":     {said("X-Other", "x"), "engine", "another writer", false},
		"a delete that fails":     {s3error(http.MethodDelete, http.StatusServiceUnavailable, "SlowDown"), "engine", "DeleteObject status 503", false},
		"a lock":                  {s3error(http.MethodDelete, http.StatusConflict, "ObjectLockedByBucketPolicy"), "locked", "", false},
		"another 409":             {s3error(http.MethodDelete, http.StatusConflict, "OperationAborted"), "engine", "status 409 OperationAborted", false},
		"the code with a 400":     {s3error(http.MethodDelete, http.StatusBadRequest, "ObjectLockedByBucketPolicy"), "engine", "status 400", false},
		"a 403":                   {s3error(http.MethodDelete, http.StatusForbidden, "AccessDenied"), "rule", "right=s3:DeleteObject\n", false},
		"a head that is a 403":    {s3error(http.MethodHead, http.StatusForbidden, "AccessDenied"), "rule", "HeadObject status 403", false},
		"a head that fails after": {after(http.StatusInternalServerError), "engine", "HeadObject status 500", true},
	} {
		t.Run(name, func(t *testing.T) {
			r := start(t, noVersions)
			var logs syncBuffer
			_, dc := deleter(t, s3.Options{S3: r.client, Bucket: bucket, Unversioned: true, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
			r.write(t, "a")
			var asked calls
			r.set(asked.record(t, c.answer))
			err := del(dc, "a")
			if !largefile.Refused(err, c.reason) {
				t.Fatalf("%v; want %s", err, c.reason)
			}
			noValue(t, err.Error())
			noValue(t, logs.String())
			r.set(nil)
			for _, s := range asked.all() {
				if strings.Contains(s, "version") || strings.Contains(s, "retention") || strings.Contains(s, "legal-hold") {
					t.Errorf("asked: %q", s)
				}
			}
			if n := asked.deletes(); n > 1 {
				t.Errorf("%d DeleteObject requests", n)
			}
			if gone := len(r.keys(t)) == 0; gone != c.gone {
				t.Errorf("gone: %v", gone)
			}
			if c.log == "" && strings.Contains(logs.String(), "right=") || !strings.Contains(logs.String(), c.log) {
				t.Errorf("the log: %s", logs.String())
			}
		})
	}
}

// TestARuleOfTheBucketWithVersions: the 409 that names a lock is locked on the way with versions too, and no other 409 is.
func TestARuleOfTheBucketWithVersions(t *testing.T) {
	for code, reason := range map[string]string{"ObjectLockedByBucketPolicy": "locked", "OperationAborted": "engine"} {
		t.Run(code, func(t *testing.T) {
			r := start(t)
			_, dc := deleter(t, s3.Options{S3: r.client, Bucket: bucket, Logger: slog.New(slog.DiscardHandler)})
			r.write(t, "a")
			r.set(s3error(http.MethodDelete, http.StatusConflict, code))
			if err := del(dc, "a"); !largefile.Refused(err, reason) {
				t.Errorf("%v; want %s", err, reason)
			}
		})
	}
}

// TestAWriterInTheMiddleWithoutVersions: a file that gets the name after the delete stays, and the delete is not a success.
func TestAWriterInTheMiddleWithoutVersions(t *testing.T) {
	r := start(t, noVersions)
	_, dc := deleter(t, s3.Options{S3: r.client, Bucket: bucket, Unversioned: true, Logger: slog.New(slog.DiscardHandler)})
	r.write(t, "a")
	heads := 0
	r.set(func(_ http.ResponseWriter, req *http.Request) bool {
		if req.Method == http.MethodHead {
			if heads++; heads == 2 {
				w := httptest.NewRecorder()
				put := httptest.NewRequestWithContext(req.Context(), http.MethodPut, "/"+bucket+"/a", strings.NewReader("second"))
				r.store.ServeHTTP(w, put)
				if w.Code != http.StatusOK {
					t.Errorf("the second write: %d", w.Code)
				}
			}
		}
		return false
	})
	if err := del(dc, "a"); !largefile.Refused(err, "engine") {
		t.Errorf("delete: %v", err)
	}
	r.set(nil)
	if got := r.read(t, "a"); got != "second" {
		t.Errorf("the file: %q", got)
	}
}

// TestTwoDeletesAtOnceWithoutVersions: both see the file, both delete it, both succeed.
func TestTwoDeletesAtOnceWithoutVersions(t *testing.T) {
	r := start(t, noVersions)
	_, dc := deleter(t, s3.Options{S3: r.client, Bucket: bucket, Unversioned: true})
	r.write(t, "a")
	var mu sync.Mutex
	deletes, both := 0, make(chan struct{})
	r.set(func(_ http.ResponseWriter, req *http.Request) bool {
		if req.Method == http.MethodDelete {
			mu.Lock()
			if deletes++; deletes == 2 {
				close(both)
			}
			mu.Unlock()
			<-both
		}
		return false
	})
	errs := make(chan error, 2)
	for range 2 {
		go func() { errs <- del(dc, "a") }()
	}
	for range 2 {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	r.set(nil)
	if keys := r.keys(t); deletes != 2 || len(keys) != 0 {
		t.Errorf("deletes %d, keys %q", deletes, keys)
	}
}

// TestOneAttemptOfDeleteObject: a 503 and a cut connection end the call after one request, also when the object is gone: nothing
// says that no other request is on its way. The next call finds what is there.
func TestOneAttemptOfDeleteObject(t *testing.T) {
	for name, c := range map[string]struct {
		cut, deleted bool
	}{"a 503": {}, "a cut connection": {cut: true}, "a cut connection, the object gone": {cut: true, deleted: true}} {
		t.Run(name, func(t *testing.T) {
			r := start(t, noVersions)
			_, dc := deleter(t, s3.Options{S3: r.client, Bucket: bucket, Unversioned: true, Logger: slog.New(slog.DiscardHandler)})
			r.write(t, "a")
			var asked calls
			unavailable := s3error(http.MethodDelete, http.StatusServiceUnavailable, "SlowDown")
			r.set(asked.record(t, func(w http.ResponseWriter, req *http.Request) bool {
				if req.Method != http.MethodDelete || !c.cut {
					return unavailable(w, req)
				}
				if c.deleted {
					r.store.ServeHTTP(httptest.NewRecorder(), req) // the store deletes
				}
				panic(http.ErrAbortHandler) // and no answer is sent
			}))
			if err := del(dc, "a"); !largefile.Refused(err, "engine") {
				t.Errorf("delete: %v", err)
			}
			if got, want := asked.all(), []string{"HEAD", "DELETE"}; !slices.Equal(got, want) {
				t.Errorf("calls: %q; want %q", got, want)
			}
			r.set(nil)
			if gone := len(r.keys(t)) == 0; gone != c.deleted {
				t.Errorf("gone: %v", gone)
			}
			if err := del(dc, "a"); err != nil || len(r.keys(t)) != 0 {
				t.Errorf("the next delete: %v", err)
			}
		})
	}
}

// TestOneAttemptOfTheNullVersion: on the way with versions too, the delete of the version "null", which a later file has as well,
// is one request.
func TestOneAttemptOfTheNullVersion(t *testing.T) {
	r := start(t)
	_, dc := deleter(t, s3.Options{S3: r.client, Bucket: bucket, Logger: slog.New(slog.DiscardHandler)})
	r.write(t, "a")
	var asked calls
	r.set(asked.record(t, func(_ http.ResponseWriter, req *http.Request) bool {
		if req.Method != http.MethodDelete {
			return false
		}
		r.store.ServeHTTP(httptest.NewRecorder(), req) // the store deletes
		panic(http.ErrAbortHandler)                    // and no answer is sent
	}))
	if err := del(dc, "a"); !largefile.Refused(err, "engine") {
		t.Errorf("delete: %v", err)
	}
	if n := asked.deletes(); n != 1 {
		t.Errorf("%d DeleteObject requests", n)
	}
}

// TestConformanceOfDeletingWithoutVersions: the kit over a store without versions, the locked case too: a rule of the bucket, which
// the proxy answers for.
func TestConformanceOfDeletingWithoutVersions(t *testing.T) {
	r := start(t, noVersions)
	d, c := driver(t, s3.Options{S3: r.client, Bucket: bucket, Prefix: "files/", Unversioned: true, Logger: slog.New(slog.DiscardHandler)})
	dc, stop := conformance.InProcessDelete(d.DeleteHandler())
	t.Cleanup(stop)
	var held sync.Map
	refuse := s3error(http.MethodDelete, http.StatusConflict, "ObjectLockedByBucketPolicy")
	r.set(func(w http.ResponseWriter, req *http.Request) bool {
		_, locked := held.Load(req.URL.Path)
		return locked && refuse(w, req)
	})
	ran := 0
	for _, res := range conformance.Run(context.Background(), c, conformance.Options{Delete: dc, Deletes: true,
		Lock: func(_ context.Context, path string) error {
			held.Store("/"+bucket+"/files/"+path, true)
			return nil
		},
	}) {
		if res.Err != nil {
			t.Errorf("%s: %v", res.Name, res.Err)
		}
		if res.Skipped == "" && (strings.Contains(res.Name, "delete") || strings.Contains(res.Name, "locked")) {
			ran++
		}
	}
	if ran != 5 {
		t.Errorf("%d cases of deleting ran; want 5", ran)
	}
}
