package s3

import (
	"context"
	"errors"
	"net/http"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"atoom.id/largefile"
)

// errVersions is a delete in a bucket that Options.Unversioned does not fit.
const errVersions = why("the setting unversioned does not fit the bucket: the store answered with a version or a delete marker")

// deleteUnversioned is Delete in a store without versions (Options.Unversioned): one DeleteObject that names no version, between two
// HeadObject. In a bucket with versions such a delete only hides the object, so it is not sent when the first answer shows a version,
// and it is not a success when its own answer does.
//
// The DeleteObject is one attempt. A request that got no answer can still be on its way: after a second attempt succeeded, it would
// delete a later file of the same name. So a lost answer or a 5xx is a failure, whatever a HeadObject would say then.
func (d *Driver) deleteUnversioned(ctx context.Context, api DeleteAPI, key *string) error {
	there, err := d.present(ctx, key)
	if err != nil || !there {
		return err
	}
	out, err := api.DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: aws.String(d.o.Bucket), Key: key}, oneAttempt)
	switch {
	case err == nil:
	case ruleLocked(err):
		return largefile.ErrLocked
	default:
		// Versions' locks are not asked: there is no version to ask about.
		if status(err) == http.StatusForbidden {
			d.lacks("s3:DeleteObject")
		}
		return fail("DeleteObject", err)
	}
	if aws.ToBool(out.DeleteMarker) || out.VersionId != nil {
		return errVersions
	}
	there, err = d.present(ctx, key)
	switch {
	case err != nil:
		return err
	case there:
		return why("an object is there after the delete: another writer added it, or the store kept it")
	}
	return nil
}

// oneAttempt keeps the client from sending a request again.
func oneAttempt(o *awss3.Options) { o.RetryMaxAttempts = 1 }

// present says whether the key holds an object, in a store without versions; absent as Stat decides it. An answer that shows a
// version, "null" too, or a delete marker is errVersions.
func (d *Driver) present(ctx context.Context, key *string) (bool, error) {
	h, err := d.head(ctx, key, "")
	if err == nil {
		if h.VersionId != nil || aws.ToBool(h.DeleteMarker) {
			return false, errVersions
		}
		return true, nil
	}
	// A 404 of an object that a marker hides says so in its headers only.
	var re *smithyhttp.ResponseError
	if errors.As(err, &re) && re.Response != nil {
		if h := re.Response.Header; h.Get("X-Amz-Version-Id") != "" || h.Get("X-Amz-Delete-Marker") != "" {
			return false, errVersions
		}
	}
	if err = d.absent(ctx, key, err); errors.Is(err, largefile.ErrAbsent) {
		return false, nil
	}
	return false, err
}

// ruleLocked says whether the store itself names a lock: a rule of the bucket holds the object. No other 409 is a lock.
func ruleLocked(err error) bool {
	return status(err) == http.StatusConflict && code(err) == "ObjectLockedByBucketPolicy"
}
