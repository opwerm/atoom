package s3

import (
	"context"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"time"

	"connectrpc.com/connect"
	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"atoom.id/largefile"
)

// DeleteAPI is what a delete calls beside [API]; *s3.Client has it. A client without it serves no delete: every call is a failure.
// No call of the driver asks to pass a lock.
type DeleteAPI interface {
	ListObjectVersions(ctx context.Context, in *awss3.ListObjectVersionsInput, opts ...func(*awss3.Options)) (*awss3.ListObjectVersionsOutput, error)
	DeleteObject(ctx context.Context, in *awss3.DeleteObjectInput, opts ...func(*awss3.Options)) (*awss3.DeleteObjectOutput, error)
	GetObjectRetention(ctx context.Context, in *awss3.GetObjectRetentionInput, opts ...func(*awss3.Options)) (*awss3.GetObjectRetentionOutput, error)
	GetObjectLegalHold(ctx context.Context, in *awss3.GetObjectLegalHoldInput, opts ...func(*awss3.Options)) (*awss3.GetObjectLegalHoldOutput, error)
}

var _ largefile.Deleter = (*Driver)(nil)

// DeleteHandler returns the path and the handler of the delete service, for a host that wants files to be deleted: it mounts it
// beside [Driver.Handler], or on a server of its own. Without this call nothing is deleted.
func (d *Driver) DeleteHandler(opts ...connect.HandlerOption) (string, http.Handler) {
	return largefile.NewDeleteHandler(d, largefile.Options{Logger: d.o.Logger}, opts...)
}

// why is a delete that failed for a reason S3 did not give as an error. It holds no key.
type why string

func (w why) Error() string    { return "s3: " + string(w) }
func (w why) LogCause() string { return string(w) }

// version is one version of one key: an object, or a delete marker.
type version struct {
	id     string
	marker bool
}

// Delete deletes every version of the object at path, delete markers too, and succeeds only when a listing after it finds none. With
// Options.Unversioned it asks for no version (unversioned.go). Without it, in a
// bucket without versions the one object has the version "null". The versions that hold bytes go first and the markers last, and
// the first delete that is refused ends the call: so a name that a marker hides does not come back to show an old version.
//
// Only the versions that the first listing showed are deleted. A version that another writer adds in the meantime was not named: it
// stays, the call fails, and the next call deletes it.
func (d *Driver) Delete(ctx context.Context, path string) error {
	if !largefile.ValidPath(path) {
		return largefile.ErrPath
	}
	key, err := d.key(path)
	if err != nil {
		return err
	}
	api, ok := d.o.S3.(DeleteAPI)
	if !ok {
		return why("the S3 client cannot delete")
	}
	if d.o.Unversioned {
		return d.deleteUnversioned(ctx, api, key)
	}
	found, err := d.versions(ctx, api, *key)
	if err != nil || len(found) == 0 {
		return err
	}
	slices.SortStableFunc(found, func(a, b version) int {
		switch {
		case a.marker == b.marker:
			return 0
		case a.marker:
			return 1
		}
		return -1
	})
	for _, v := range found {
		// "null" is not the name of one version for ever: a later file of the same name has it too, in a bucket without versions or
		// with them suspended. So its delete is one attempt, as that of deleteUnversioned is.
		var once []func(*awss3.Options)
		if v.id == "null" {
			once = append(once, oneAttempt)
		}
		_, err := api.DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: aws.String(d.o.Bucket), Key: key, VersionId: aws.String(v.id)}, once...)
		switch {
		case err == nil || code(err) == "NoSuchVersion" || code(err) == "NoSuchKey":
		case status(err) == http.StatusForbidden:
			return d.refused(ctx, api, key, v, err)
		case ruleLocked(err):
			return largefile.ErrLocked
		default:
			return fail("DeleteObject", err)
		}
	}
	left, err := d.versions(ctx, api, *key)
	switch {
	case err != nil:
		return err
	case len(left) != 0:
		return why("a version is there after the delete: another writer added it, or the store kept one")
	}
	return nil
}

// versions is every version and delete marker of exactly key. A listing goes by prefix, so it gives longer keys too: they come
// after the key, and end the listing.
func (d *Driver) versions(ctx context.Context, api DeleteAPI, key string) ([]version, error) {
	in := &awss3.ListObjectVersionsInput{Bucket: aws.String(d.o.Bucket), Prefix: aws.String(key), EncodingType: types.EncodingTypeUrl}
	var found []version
	for {
		out, err := api.ListObjectVersions(ctx, in)
		if err != nil {
			if status(err) == http.StatusForbidden {
				d.lacks("s3:ListBucketVersions")
			}
			return nil, fail("ListObjectVersions", err)
		}
		decode := func(s *string) (string, error) {
			if out.EncodingType != types.EncodingTypeUrl {
				return aws.ToString(s), nil
			}
			v, err := url.QueryUnescape(aws.ToString(s))
			if err != nil {
				return "", why("a key of the listing does not decode")
			}
			return v, nil
		}
		past := false
		add := func(k, id *string, marker bool) error {
			got, err := decode(k)
			switch {
			case err != nil:
				return err
			case got > key:
				past = true
			case got == key && aws.ToString(id) == "":
				// A delete without a version would only hide the object, and succeed also under a lock.
				return why("a version of the listing has no id")
			case got == key:
				found = append(found, version{id: aws.ToString(id), marker: marker})
			}
			return nil
		}
		for _, v := range out.Versions {
			if err := add(v.Key, v.VersionId, false); err != nil {
				return nil, err
			}
		}
		for _, m := range out.DeleteMarkers {
			if err := add(m.Key, m.VersionId, true); err != nil {
				return nil, err
			}
		}
		if past || !aws.ToBool(out.IsTruncated) {
			return found, nil
		}
		next, err := decode(out.NextKeyMarker)
		if err != nil {
			return nil, err
		}
		if next == "" || (next == aws.ToString(in.KeyMarker) && aws.ToString(out.NextVersionIdMarker) == aws.ToString(in.VersionIdMarker)) {
			return nil, why("the listing of versions does not go on")
		}
		in.KeyMarker, in.VersionIdMarker = aws.String(next), out.NextVersionIdMarker
	}
}

// refused says what a 403 of DeleteObject was. S3 answers the delete of a locked version as it answers a caller without the right,
// so the version's retention and legal hold are asked: only one of them can prove a lock. A delete marker has neither.
func (d *Driver) refused(ctx context.Context, api DeleteAPI, key *string, v version, cause error) error {
	asked := true // whether S3 said of both locks that there is none, or that it has ended
	if !v.marker {
		// The two are independent of each other: both are asked unless the first one proves the lock.
		r, err := api.GetObjectRetention(ctx, &awss3.GetObjectRetentionInput{Bucket: aws.String(d.o.Bucket), Key: key, VersionId: aws.String(v.id)})
		switch {
		case err == nil:
			if r.Retention != nil && aws.ToTime(r.Retention.RetainUntilDate).After(time.Now()) {
				return largefile.ErrLocked
			}
		case status(err) == http.StatusForbidden:
			asked = false
			d.lacks("s3:GetObjectRetention")
		case !noLock(err):
			asked = false
		}
		h, err := api.GetObjectLegalHold(ctx, &awss3.GetObjectLegalHoldInput{Bucket: aws.String(d.o.Bucket), Key: key, VersionId: aws.String(v.id)})
		switch {
		case err == nil:
			if h.LegalHold != nil && h.LegalHold.Status == types.ObjectLockLegalHoldStatusOn {
				return largefile.ErrLocked
			}
		case status(err) == http.StatusForbidden:
			asked = false
			d.lacks("s3:GetObjectLegalHold")
		case !noLock(err):
			asked = false
		}
	}
	if asked {
		d.lacks("s3:DeleteObjectVersion")
	}
	return fail("DeleteObject", cause)
}

// noLock says whether S3 answered that the version has no such lock: none was set, or the bucket has no Object Lock.
func noLock(err error) bool {
	c := code(err)
	return c == "NoSuchObjectLockConfiguration" || c == "InvalidRequest"
}

// lacks logs, once for each right in the life of the driver, the right that a refused delete shows to be missing.
func (d *Driver) lacks(right string) {
	if d.unnamed(right) {
		d.logger().Warn("a delete was refused and no lock explains it: the driver may lack a right", "right", right)
	}
}

// unnamed says whether no line of the log has named right yet, and takes it that the caller now does.
func (d *Driver) unnamed(right string) bool {
	_, said := d.named.LoadOrStore(right, true)
	return !said
}

func (d *Driver) logger() *slog.Logger {
	if d.o.Logger != nil {
		return d.o.Logger
	}
	return slog.Default()
}
