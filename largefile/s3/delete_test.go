package s3_test

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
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

// deleter is a driver with both its services.
func deleter(t *testing.T, o s3.Options) (largefile.Client, largefile.DeleteClient) {
	t.Helper()
	d, c := driver(t, o)
	dc, stop := conformance.InProcessDelete(d.DeleteHandler())
	t.Cleanup(stop)
	return c, dc
}

func del(c largefile.DeleteClient, path string) error {
	_, err := c.Delete(context.Background(), connect.NewRequest(&largefilev1alpha1.DeleteRequest{Path: path}))
	return err
}

func (r *rig) versioned(t *testing.T) {
	t.Helper()
	if _, err := r.client.PutBucketVersioning(context.Background(), &awss3.PutBucketVersioningInput{
		Bucket: aws.String(bucket), VersioningConfiguration: &types.VersioningConfiguration{Status: types.BucketVersioningStatusEnabled},
	}); err != nil {
		t.Fatal(err)
	}
}

// all is every version and delete marker of the bucket, as "key id" and, for a marker, "key id marker".
func (r *rig) all(t *testing.T) (all []string) {
	t.Helper()
	out, err := r.client.ListObjectVersions(context.Background(), &awss3.ListObjectVersionsInput{Bucket: aws.String(bucket)})
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range out.Versions {
		all = append(all, aws.ToString(v.Key)+" "+aws.ToString(v.VersionId))
	}
	for _, m := range out.DeleteMarkers {
		all = append(all, aws.ToString(m.Key)+" "+aws.ToString(m.VersionId)+" marker")
	}
	slices.Sort(all)
	return all
}

func (r *rig) write(t *testing.T, key string) {
	t.Helper()
	if _, err := r.client.PutObject(context.Background(), &awss3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), Body: strings.NewReader(key)}); err != nil {
		t.Fatal(err)
	}
}

// hide is a delete without a version: it adds a delete marker.
func (r *rig) hide(t *testing.T, key string) {
	t.Helper()
	if _, err := r.client.DeleteObject(context.Background(), &awss3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)}); err != nil {
		t.Fatal(err)
	}
}

func (r *rig) retain(ctx context.Context, key string, mode types.ObjectLockRetentionMode, until time.Time) error {
	_, err := r.client.PutObjectRetention(ctx, &awss3.PutObjectRetentionInput{Bucket: aws.String(bucket), Key: aws.String(key),
		Retention: &types.ObjectLockRetention{Mode: mode, RetainUntilDate: aws.Time(until)}})
	return err
}

func (r *rig) holdOn(t *testing.T, key string) {
	t.Helper()
	if _, err := r.client.PutObjectLegalHold(context.Background(), &awss3.PutObjectLegalHoldInput{Bucket: aws.String(bucket), Key: aws.String(key),
		LegalHold: &types.ObjectLockLegalHold{Status: types.ObjectLockLegalHoldStatusOn}}); err != nil {
		t.Fatal(err)
	}
}

func forbidden(w http.ResponseWriter) bool {
	w.WriteHeader(http.StatusForbidden)
	_, _ = fmt.Fprint(w, "<Error><Code>AccessDenied</Code><Message>secret-backend-text</Message></Error>")
	return true
}

// TestConformanceOfDeleting runs the kit over a bucket with versions and one without, with the delete service asked for and
// without it. A file is locked by a retention, in the bucket with versions.
func TestConformanceOfDeleting(t *testing.T) {
	const prefix = "files/of one/"
	for name, versions := range map[string]bool{"without versions": false, "with versions": true} {
		t.Run(name, func(t *testing.T) {
			r := start(t)
			if versions {
				r.versioned(t)
			}
			d, c := driver(t, s3.Options{S3: r.client, Bucket: bucket, Prefix: prefix, Logger: slog.New(slog.DiscardHandler)})
			asked, stop := conformance.InProcessDelete(d.DeleteHandler())
			t.Cleanup(stop)
			_, h := d.Handler()
			notAsked, stop := conformance.InProcessDelete("/", h)
			t.Cleanup(stop)
			on := conformance.Options{Delete: asked, Deletes: true}
			want := 4
			if versions {
				want = 5
				on.Lock = func(ctx context.Context, path string) error {
					return r.retain(ctx, prefix+path, types.ObjectLockRetentionModeGovernance, time.Now().Add(time.Hour))
				}
			}
			for _, run := range []struct {
				o    conformance.Options
				want int
			}{{on, want}, {conformance.Options{Delete: notAsked}, 1}} {
				ran := 0
				for _, res := range conformance.Run(context.Background(), c, run.o) {
					if res.Err != nil {
						t.Errorf("deletes %v: %s: %v", run.o.Deletes, res.Name, res.Err)
					}
					if res.Skipped == "" && (strings.Contains(res.Name, "delete") || strings.Contains(res.Name, "locked")) {
						ran++
					}
				}
				if ran != run.want {
					t.Errorf("deletes %v: %d cases of deleting ran; want %d", run.o.Deletes, ran, run.want)
				}
			}
		})
	}
}

// TestEveryVersionOfExactlyThisKey: versions and markers go, page after page, the markers last, each by its id, with no bypass;
// longer keys, which the listing by prefix gives too, stay.
func TestEveryVersionOfExactlyThisKey(t *testing.T) {
	r := start(t)
	r.versioned(t)
	_, dc := deleter(t, s3.Options{S3: r.client, Bucket: bucket, Prefix: "p/"})
	for _, k := range []string{"p/a-b", "p/a/b", "p/a0", "a", "p/a", "p/a", "p/a"} {
		r.write(t, k)
	}
	r.hide(t, "p/a")
	r.write(t, "p/a")
	r.hide(t, "p/a")
	r.hide(t, "p/a-b")
	before := r.all(t)
	var others, markers []string
	for _, v := range before {
		f := strings.Fields(v)
		if f[0] != "p/a" {
			others = append(others, v)
		} else if len(f) == 3 {
			markers = append(markers, f[1])
		}
	}
	var deleted []string
	r.set(func(_ http.ResponseWriter, req *http.Request) bool {
		q := req.URL.Query()
		switch {
		case req.Method == http.MethodGet && q.Has("versions"):
			q.Set("max-keys", "2") // several pages for one key
			req.URL.RawQuery = q.Encode()
		case req.Method == http.MethodDelete:
			if req.Header.Get("X-Amz-Bypass-Governance-Retention") != "" {
				t.Error("a delete asked to bypass a lock")
			}
			deleted = append(deleted, q.Get("versionId"))
		}
		return false
	})
	if err := del(dc, "a"); err != nil {
		t.Fatal(err)
	}
	r.set(nil)
	if after := r.all(t); !slices.Equal(after, others) {
		t.Errorf("left: %q; want %q", after, others)
	}
	if len(deleted) != len(before)-len(others) || len(deleted) != 6 || slices.Contains(deleted, "") {
		t.Fatalf("deleted: %q", deleted)
	}
	for i, id := range deleted {
		if slices.Contains(markers, id) != (i >= len(deleted)-len(markers)) {
			t.Errorf("the markers are not last: %q, markers %q", deleted, markers)
		}
	}
}

// TestALockAndAMissingRight: locked only when a retention or a hold proves it; else rule, and the log names a right once.
func TestALockAndAMissingRight(t *testing.T) {
	compliance := types.ObjectLockRetentionModeCompliance
	later, earlier := time.Now().Add(time.Hour), time.Now().Add(-time.Hour)
	retained := func(t *testing.T, r *rig) {
		if err := r.retain(context.Background(), "a", compliance, later); err != nil {
			t.Fatal(err)
		}
	}
	// refuse answers 403 to the requests of one kind.
	refuse := func(method, query string) func(http.ResponseWriter, *http.Request) bool {
		return func(w http.ResponseWriter, req *http.Request) bool {
			return req.Method == method && req.URL.Query().Has(query) && forbidden(w)
		}
	}
	both := func(a, b func(http.ResponseWriter, *http.Request) bool) func(http.ResponseWriter, *http.Request) bool {
		return func(w http.ResponseWriter, req *http.Request) bool { return a(w, req) || b(w, req) }
	}
	noDelete := func(w http.ResponseWriter, req *http.Request) bool {
		return req.Method == http.MethodDelete && forbidden(w)
	}
	for name, c := range map[string]struct {
		lock   func(*testing.T, *rig)
		answer func(http.ResponseWriter, *http.Request) bool
		reason string
		right  string // that the log names, when any
	}{
		"a retention":        {retained, nil, "locked", ""},
		"a hold":             {func(t *testing.T, r *rig) { r.holdOn(t, "a") }, nil, "locked", ""},
		"a marker over it":   {func(t *testing.T, r *rig) { retained(t, r); r.hide(t, "a") }, nil, "locked", ""},
		"a hold, no asking":  {func(t *testing.T, r *rig) { r.holdOn(t, "a") }, refuse(http.MethodGet, "retention"), "locked", "s3:GetObjectRetention"},
		"no lock":            {nil, noDelete, "rule", "s3:DeleteObjectVersion"},
		"no retention asked": {nil, both(noDelete, refuse(http.MethodGet, "retention")), "rule", "s3:GetObjectRetention"},
		"no hold asked":      {nil, both(noDelete, refuse(http.MethodGet, "legal-hold")), "rule", "s3:GetObjectLegalHold"},
		"a lock not seen":    {retained, both(refuse(http.MethodGet, "retention"), refuse(http.MethodGet, "legal-hold")), "rule", "s3:GetObjectLegalHold"},
		"no listing":         {nil, refuse(http.MethodGet, "versions"), "rule", "s3:ListBucketVersions"},
		"a retention that has ended": {func(t *testing.T, r *rig) {
			if err := r.retain(context.Background(), "a", compliance, earlier); err != nil {
				t.Fatal(err)
			}
		}, noDelete, "rule", "s3:DeleteObjectVersion"},
	} {
		t.Run(name, func(t *testing.T) {
			r := start(t)
			r.versioned(t)
			var logs syncBuffer
			_, dc := deleter(t, s3.Options{S3: r.client, Bucket: bucket, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
			r.write(t, "a")
			if c.lock != nil {
				c.lock(t, r)
			}
			before := r.all(t)
			r.set(c.answer)
			for range 2 {
				err := del(dc, "a")
				code := connect.CodePermissionDenied
				if c.reason == "locked" {
					code = connect.CodeFailedPrecondition
				}
				if !largefile.Refused(err, c.reason) || connect.CodeOf(err) != code {
					t.Fatalf("%v; want %s", err, c.reason)
				}
				noValue(t, err.Error())
			}
			r.set(nil)
			if after := r.all(t); !slices.Equal(after, before) {
				t.Errorf("the bucket had %q and has %q", before, after)
			}
			if c.right != "" && strings.Count(logs.String(), "right="+c.right) != 1 {
				t.Errorf("the log does not name %s once: %s", c.right, logs.String())
			}
			if c.right == "" && strings.Contains(logs.String(), "right=") {
				t.Errorf("the log names a right: %s", logs.String())
			}
			noValue(t, logs.String())
		})
	}
}

// TestADeleteIsSuccessOnlyWhenNothingIsLeft: a store that says it deleted and did not, one that fails, a bucket that is not there
// and a client that cannot delete are all failures.
func TestADeleteIsSuccessOnlyWhenNothingIsLeft(t *testing.T) {
	r := start(t)
	var logs syncBuffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	_, dc := deleter(t, s3.Options{S3: r.client, Bucket: bucket, Logger: log})
	r.write(t, "secret-name")
	engine := func(what string, c largefile.DeleteClient) {
		t.Helper()
		err := del(c, "secret-name")
		if !largefile.Refused(err, "engine") {
			t.Errorf("%s: %v", what, err)
			return
		}
		noValue(t, err.Error())
	}
	status := func(method string, code int) func(http.ResponseWriter, *http.Request) bool {
		return func(w http.ResponseWriter, req *http.Request) bool {
			if req.Method != method {
				return false
			}
			w.WriteHeader(code)
			return true
		}
	}
	r.set(status(http.MethodDelete, http.StatusNoContent))
	engine("a delete that did nothing", dc)
	r.set(status(http.MethodDelete, http.StatusServiceUnavailable))
	engine("a delete that fails", dc)
	r.set(status(http.MethodGet, http.StatusInternalServerError))
	engine("a listing that fails", dc)
	r.set(nil)
	_, wrong := deleter(t, s3.Options{S3: r.client, Bucket: "secret-bucket", Logger: log})
	engine("no bucket", wrong)
	_, cannot := deleter(t, s3.Options{S3: struct{ s3.API }{r.client}, Bucket: bucket, Logger: log})
	engine("a client that cannot delete", cannot)
	if keys := r.keys(t); !slices.Equal(keys, []string{"secret-name"}) {
		t.Errorf("keys: %v", keys)
	}
	noValue(t, logs.String())
}

// TestAWriterInTheMiddle: a file that another writer puts under the name after its versions were listed was not named. It stays,
// the delete is not a success, and the next one deletes it.
func TestAWriterInTheMiddle(t *testing.T) {
	for name, versions := range map[string]bool{"without versions": false, "with versions": true} {
		t.Run(name, func(t *testing.T) {
			r := start(t)
			if versions {
				r.versioned(t)
			}
			c, dc := deleter(t, s3.Options{S3: r.client, Bucket: bucket, Logger: slog.New(slog.DiscardHandler)})
			if err := put(c, "a", []byte("first")); err != nil {
				t.Fatal(err)
			}
			listings, second := 0, make(chan error, 1)
			r.set(func(_ http.ResponseWriter, req *http.Request) bool {
				if req.Method == http.MethodGet && req.URL.Query().Has("versions") {
					// The second listing is the one after the deletes: the name is free, and a Create takes it.
					if listings++; listings == 2 {
						second <- put(c, "a", []byte("second"))
					}
				}
				return false
			})
			if err := del(dc, "a"); !largefile.Refused(err, "engine") {
				t.Errorf("delete: %v", err)
			}
			if err := <-second; err != nil {
				t.Fatal(err)
			}
			r.set(nil)
			rd, _, err := largefile.Open(context.Background(), c, "a", 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			var got bytes.Buffer
			_, err = got.ReadFrom(rd)
			_ = rd.Close()
			if err != nil || got.String() != "second" {
				t.Errorf("the file: %q, %v", got.String(), err)
			}
			if err := del(dc, "a"); err != nil || len(r.all(t)) != 0 {
				t.Errorf("the next delete: %v, %q", err, r.all(t))
			}
		})
	}
}
