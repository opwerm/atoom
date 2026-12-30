// Package s3 is the Amazon S3 driver of the large file port, atoom.largefile.v1alpha1, in Go, over one bucket and key prefix that
// the host names. The Go module is atoom.id/largefile/s3. A Go program mounts its handler in its own process
// ([Driver.Handler]); the program atoom-aws (programs/aws) serves it on a socket.
//
//   - Create is one PutObject with If-None-Match: *, so that S3 refuses it when the key holds an object: of any number of writers
//     exactly one wins, and nothing is replaced. The object is streamed: one message of the port is in memory at a time.
//   - The PutObject carries the SHA-256 of the file in x-amz-checksum-sha256, so that S3 refuses bytes that do not have it. The
//     last of the bytes are sent only when the whole stream of the caller has been checked. The body is not signed piece by piece
//     (UNSIGNED-PAYLOAD): it is not read twice.
//   - It is one attempt: a stream cannot be sent again. An outcome that is not known (no answer, a 5xx, a conflict with another
//     write of the same name that is in flight) is unavailable, for the caller to ask with Stat or to send again.
//   - Only NoSuchKey, or a 404 of HeadObject that a listing of the bucket confirms, is an absent file: a wrong or missing bucket
//     never reads as an empty one.
//
// Nothing is deleted, unless a host mounts [Driver.DeleteHandler] too (delete.go).
//
// One PutObject takes at most 5 GiB. A larger file goes in pieces, which is a multipart upload (parts.go).
//
// The bucket, the prefix, the KMS key, the client and its credentials are the host's.
package s3

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"atoom.id/largefile"
)

const (
	// ObjectMax is the largest object of one PutObject, and the default of [Options.MaxFileBytes].
	ObjectMax = 5 << 30
	// keyMax is the most bytes of an S3 key.
	keyMax = 1024
)

// API is the part of the S3 client the driver calls; *s3.Client is one. The driver makes the PutObject, and a DeleteObject that
// names no version or the version "null", one attempt with a per-call option, which *s3.Client applies over its own retryer;
// another implementation, or a wrapper that retries, must make them one attempt too.
type API interface {
	PutObject(ctx context.Context, in *awss3.PutObjectInput, opts ...func(*awss3.Options)) (*awss3.PutObjectOutput, error)
	GetObject(ctx context.Context, in *awss3.GetObjectInput, opts ...func(*awss3.Options)) (*awss3.GetObjectOutput, error)
	HeadObject(ctx context.Context, in *awss3.HeadObjectInput, opts ...func(*awss3.Options)) (*awss3.HeadObjectOutput, error)
	ListObjectsV2(ctx context.Context, in *awss3.ListObjectsV2Input, opts ...func(*awss3.Options)) (*awss3.ListObjectsV2Output, error)
}

// Options are what the driver needs.
type Options struct {
	// S3 is the S3 client. Required.
	S3 API
	// Bucket is the bucket. Required.
	Bucket string
	// Prefix is put before every path to make the key: empty, or path segments ending in "/". The driver lists and reads nothing
	// outside it.
	Prefix string
	// MaxFileBytes is the largest file of one Create; 0 is [ObjectMax], and no more than it.
	MaxFileBytes int64
	// MaxUploadBytes is the largest file in pieces; 0 is MaxFileBytes when that is set, else [UploadMax], and no more than it.
	MaxUploadBytes int64
	// Pieces turns uploads in pieces on or off. Nil is on, and off with Unversioned: the completion of an upload rests on
	// If-None-Match: *, and a server of S3's protocol that ignores it would replace a file.
	Pieces *bool
	// SSEKMSKeyID, when not empty, is the KMS key every PutObject asks S3 to encrypt the object with (SSE-KMS). Empty: no encryption
	// header, and the bucket's default encryption applies.
	SSEKMSKeyID string
	// Unversioned says that the store keeps no versions: a delete then names none and lists none. It is for a server of S3's
	// protocol that has no versions. The driver never finds this out by itself. Off by default.
	Unversioned bool
	// Limits bound the waits for a caller.
	Limits largefile.Limits
	// Logger receives the lines of the driver; nil means slog.Default().
	Logger *slog.Logger
}

// ErrOptions is an [Options] that cannot make a driver.
var ErrOptions = errors.New("s3: the options are incomplete or out of range")

// Driver is the store over one bucket and prefix.
type Driver struct {
	o     Options
	named sync.Map // the rights that a line of the log has named (lacks)
}

var _ largefile.Backend = (*Driver)(nil)

// New makes the driver of the bucket in o. It makes no call: the bucket is first reached by a request.
func New(o Options) (*Driver, error) {
	switch {
	case o.S3 == nil || o.Bucket == "":
		return nil, errors.Join(ErrOptions, errors.New("s3: Options.S3 and Options.Bucket are required"))
	case o.Prefix != "" && (!strings.HasSuffix(o.Prefix, "/") || !largefile.ValidPath(strings.TrimSuffix(o.Prefix, "/"))):
		return nil, errors.Join(ErrOptions, errors.New("s3: Options.Prefix is empty or path segments ending in /"))
	case o.MaxFileBytes < 0 || o.MaxFileBytes > ObjectMax:
		return nil, errors.Join(ErrOptions, errors.New("s3: Options.MaxFileBytes is between 0 and 5 GiB"))
	case o.MaxUploadBytes < 0 || o.MaxUploadBytes > UploadMax:
		return nil, errors.Join(ErrOptions, errors.New("s3: Options.MaxUploadBytes is between 0 and 5 TiB"))
	}
	// A host that bounded its files and says nothing of uploads in pieces bounds both.
	if o.MaxUploadBytes == 0 {
		o.MaxUploadBytes = o.MaxFileBytes
	}
	if o.MaxUploadBytes == 0 {
		o.MaxUploadBytes = UploadMax
	}
	if o.MaxFileBytes == 0 {
		o.MaxFileBytes = ObjectMax
	}
	return &Driver{o: o}, nil
}

// Handler returns the path and the handler of the port, to mount on a server or an in-memory transport.
func (d *Driver) Handler(opts ...connect.HandlerOption) (string, http.Handler) {
	return largefile.NewHandler(d, largefile.Options{Limits: d.o.Limits, Logger: d.o.Logger}, opts...)
}

// MaxFileBytes is the largest file of one Create.
func (d *Driver) MaxFileBytes() int64 { return d.o.MaxFileBytes }

// failure is a failure of S3: the log has its status and code, never its text, which names keys and buckets.
type failure struct {
	call string
	err  error
}

func (f failure) Error() string { return "s3: " + f.call + " failed" }
func (f failure) Unwrap() error { return f.err }

// LogCause is what largefile.Cause says of it.
func (f failure) LogCause() string {
	s := f.call
	if c := status(f.err); c != 0 {
		s += " status " + strconv.Itoa(c)
	}
	// The code is a word of S3's; anything else that a server puts there stays out.
	if c := code(f.err); c != "" && len(c) <= 64 && strings.IndexFunc(c, func(r rune) bool { return r < 'A' || r > 'z' }) < 0 {
		s += " " + c
	}
	return s
}

func fail(call string, err error) error {
	if status(err) == http.StatusForbidden {
		return errors.Join(largefile.ErrDenied, failure{call, err})
	}
	return failure{call, err}
}

// status is the HTTP status of an S3 error, or 0.
func status(err error) int {
	var re interface{ HTTPStatusCode() int }
	if errors.As(err, &re) {
		return re.HTTPStatusCode()
	}
	return 0
}

func code(err error) string {
	var ae smithy.APIError
	if errors.As(err, &ae) {
		return ae.ErrorCode()
	}
	return ""
}

func (d *Driver) key(path string) (*string, error) {
	if len(d.o.Prefix)+len(path) > keyMax {
		return nil, largefile.ErrPath
	}
	return aws.String(d.o.Prefix + path), nil
}

func (d *Driver) head(ctx context.Context, key *string, mode types.ChecksumMode) (*awss3.HeadObjectOutput, error) {
	return d.o.S3.HeadObject(ctx, &awss3.HeadObjectInput{Bucket: aws.String(d.o.Bucket), Key: key, ChecksumMode: mode})
}

// once makes the PutObject one attempt, with a body that is read once: it is not hashed for the signature before it is sent.
func once(o *awss3.Options) {
	o.RetryMaxAttempts = 1
	o.APIOptions = append(o.APIOptions, v4.SwapComputePayloadSHA256ForUnsignedPayloadMiddleware)
}

// Create writes the object when the key is free.
func (d *Driver) Create(ctx context.Context, f largefile.File, body io.Reader) error {
	key, err := d.key(f.Path)
	if err != nil {
		return err
	}
	// A name that is taken is said before the bytes are sent. The condition of the PutObject decides.
	if _, err := d.head(ctx, key, ""); err == nil {
		return largefile.ErrTaken
	}
	if f.Size == 0 {
		body = bytes.NewReader(nil)
	}
	in := &awss3.PutObjectInput{
		Bucket: aws.String(d.o.Bucket), Key: key, Body: body, ContentLength: aws.Int64(f.Size), IfNoneMatch: aws.String("*"),
		ChecksumAlgorithm: types.ChecksumAlgorithmSha256, ChecksumSHA256: aws.String(base64.StdEncoding.EncodeToString(f.SHA256[:])),
	}
	if d.o.SSEKMSKeyID != "" {
		in.ServerSideEncryption = types.ServerSideEncryptionAwsKms
		in.SSEKMSKeyId = aws.String(d.o.SSEKMSKeyID)
	}
	_, err = d.o.S3.PutObject(ctx, in, once)
	switch {
	case err == nil:
		return nil
	case status(err) == http.StatusPreconditionFailed:
		return largefile.ErrTaken
	case code(err) == "BadDigest":
		return largefile.ErrDigest
	}
	// A 409 too: the other write may fail, and then the name is free.
	return fail("PutObject", err)
}

// absent confirms a 404 of HeadObject, which has no code: the bucket answers a listing, and holds no such key.
func (d *Driver) absent(ctx context.Context, key *string, err error) error {
	if status(err) != http.StatusNotFound {
		return fail("HeadObject", err)
	}
	if _, err := d.o.S3.ListObjectsV2(ctx, &awss3.ListObjectsV2Input{Bucket: aws.String(d.o.Bucket), Prefix: key, MaxKeys: aws.Int32(1)}); err != nil {
		return fail("ListObjectsV2", err)
	}
	return largefile.ErrAbsent
}

// Open reads an object from offset.
func (d *Driver) Open(ctx context.Context, path string, offset, length int64) (io.ReadCloser, int64, error) {
	key, err := d.key(path)
	if err != nil {
		return nil, 0, err
	}
	in := &awss3.GetObjectInput{Bucket: aws.String(d.o.Bucket), Key: key}
	if offset > 0 || length > 0 {
		r := "bytes=" + strconv.FormatInt(offset, 10) + "-"
		if length > 0 && offset <= 1<<62 && length <= 1<<62 {
			r += strconv.FormatInt(offset+length-1, 10)
		}
		in.Range = aws.String(r)
	}
	out, err := d.o.S3.GetObject(ctx, in)
	switch {
	case err == nil:
	case code(err) == "NoSuchKey":
		return nil, 0, largefile.ErrAbsent
	case status(err) == http.StatusRequestedRangeNotSatisfiable:
		// The offset is at or past the end: there are no bytes, and the caller is told the size.
		h, err := d.head(ctx, key, "")
		if err != nil {
			return nil, 0, d.absent(ctx, key, err)
		}
		return io.NopCloser(bytes.NewReader(nil)), aws.ToInt64(h.ContentLength), nil
	default:
		return nil, 0, fail("GetObject", err)
	}
	size := aws.ToInt64(out.ContentLength)
	if in.Range != nil {
		// "bytes a-b/size". An answer without it is the whole object from a server that ignored the range.
		_, total, ok := strings.Cut(aws.ToString(out.ContentRange), "/")
		n, err := strconv.ParseInt(total, 10, 64)
		if !ok || err != nil || n < 0 {
			_ = out.Body.Close()
			return nil, 0, failure{call: "GetObject", err: errors.New("no size of the range")}
		}
		size = n
	}
	return out.Body, size, nil
}

// Stat says what S3 knows of an object, and the SHA-256 it has checked when it holds one of the whole object.
func (d *Driver) Stat(ctx context.Context, path string) (largefile.Info, error) {
	key, err := d.key(path)
	if err != nil {
		return largefile.Info{}, err
	}
	h, err := d.head(ctx, key, types.ChecksumModeEnabled)
	if err != nil {
		return largefile.Info{}, d.absent(ctx, key, err)
	}
	i := largefile.Info{Path: path, Size: aws.ToInt64(h.ContentLength), Time: aws.ToTime(h.LastModified)}
	// A checksum of an upload in parts ("...-3") is not the hash of the file, and does not decode.
	if sum, err := base64.StdEncoding.DecodeString(aws.ToString(h.ChecksumSHA256)); err == nil && len(sum) == 32 {
		i.SHA256 = (*[32]byte)(sum)
	}
	return i, nil
}

// List answers one page of the files under a prefix, in byte order. The page token is the last path of the page before.
func (d *Driver) List(ctx context.Context, prefix, token string, size int) ([]largefile.Info, string, error) {
	if token != "" && !largefile.ValidPath(token) {
		return nil, "", largefile.ErrPath
	}
	// A key may hold characters XML 1.0 cannot carry, so S3 is asked to answer the keys URL encoded.
	in := &awss3.ListObjectsV2Input{Bucket: aws.String(d.o.Bucket), Prefix: aws.String(d.o.Prefix + prefix), EncodingType: types.EncodingTypeUrl}
	if token != "" {
		in.StartAfter = aws.String(d.o.Prefix + token)
	}
	var page []largefile.Info
	for {
		in.MaxKeys = aws.Int32(int32(min(size+1-len(page), 1000))) //nolint:gosec // at most 1000
		out, err := d.o.S3.ListObjectsV2(ctx, in)
		if err != nil {
			return nil, "", fail("ListObjectsV2", err)
		}
		for _, o := range out.Contents {
			key := aws.ToString(o.Key)
			if out.EncodingType == types.EncodingTypeUrl {
				if key, err = url.QueryUnescape(key); err != nil {
					return nil, "", failure{call: "ListObjectsV2", err: err}
				}
			}
			p := strings.TrimPrefix(key, d.o.Prefix)
			if !utf8.ValidString(p) || !largefile.ValidPath(p) || p <= token {
				continue // not a file of the port, or one a lenient store answered again
			}
			if len(page) == size {
				return page, page[size-1].Path, nil
			}
			page = append(page, largefile.Info{Path: p, Size: aws.ToInt64(o.Size), Time: aws.ToTime(o.LastModified)})
		}
		if !aws.ToBool(out.IsTruncated) || out.NextContinuationToken == nil {
			return page, "", nil
		}
		in.ContinuationToken = out.NextContinuationToken
	}
}
