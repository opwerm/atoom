package s3

// The upload in pieces (record 0093, section 4; largefile/docs/parts-design.md) is a multipart upload of S3. Nothing is kept
// beside it: the token is what Begin was told of the file, and the upload id.

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"net/http"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"atoom.id/largefile"
)

const (
	// PartMin is the smallest part of S3, the last one apart, which may be smaller.
	PartMin = 5 << 20
	// PartMax is the largest part of S3.
	PartMax = 5 << 30
	// UploadMax is the largest file of an upload in pieces, and the default of [Options.MaxUploadBytes].
	UploadMax = 5 << 40

	tokenHead = 1 + 8 + 8 + 32
)

// PartsAPI is what an upload in pieces calls beside [API]; *s3.Client has it. A client without it serves none. The driver makes
// UploadPart and CompleteMultipartUpload one attempt with a per-call option.
type PartsAPI interface {
	CreateMultipartUpload(ctx context.Context, in *awss3.CreateMultipartUploadInput, opts ...func(*awss3.Options)) (*awss3.CreateMultipartUploadOutput, error)
	UploadPart(ctx context.Context, in *awss3.UploadPartInput, opts ...func(*awss3.Options)) (*awss3.UploadPartOutput, error)
	ListParts(ctx context.Context, in *awss3.ListPartsInput, opts ...func(*awss3.Options)) (*awss3.ListPartsOutput, error)
	CompleteMultipartUpload(ctx context.Context, in *awss3.CompleteMultipartUploadInput, opts ...func(*awss3.Options)) (*awss3.CompleteMultipartUploadOutput, error)
	AbortMultipartUpload(ctx context.Context, in *awss3.AbortMultipartUploadInput, opts ...func(*awss3.Options)) (*awss3.AbortMultipartUploadOutput, error)
}

var _ largefile.Uploader = (*Driver)(nil)

// The rights of the calls of an upload in pieces, as the log names them.
const (
	// A role that lacks kms:Decrypt is refused by the same calls, so both are named.
	rightPut   = "s3:PutObject, or kms:Decrypt with a KMS key"
	rightList  = "s3:ListMultipartUploadParts"
	rightAbort = "s3:AbortMultipartUpload"
)

// failPart is fail for a call of an upload in pieces: a refusal for lack of a right also names the right, once.
func (d *Driver) failPart(call, right string, err error) error {
	if status(err) == http.StatusForbidden && d.unnamed(right) {
		d.logger().Warn("a call of an upload in pieces was refused: the driver may lack a right", "right", right)
	}
	return fail(call, err)
}

// pieces says whether the driver takes uploads in pieces.
func (d *Driver) pieces() bool {
	if d.o.Pieces != nil {
		return *d.o.Pieces
	}
	return !d.o.Unversioned
}

// PieceLimits are those of a multipart upload, or none for a client that has no such calls and where pieces are off.
func (d *Driver) PieceLimits() largefile.PieceLimits {
	if _, ok := d.o.S3.(PartsAPI); !ok || !d.pieces() {
		return largefile.PieceLimits{}
	}
	return largefile.PieceLimits{Min: PartMin, Max: PartMax, Count: largefile.MaxPieces, File: d.o.MaxUploadBytes}
}

// multipart is what a token holds.
type multipart struct {
	size, piece int64
	sum         [32]byte
	id          string
}

func (m multipart) token() []byte {
	b := make([]byte, tokenHead, tokenHead+len(m.id))
	b[0] = 1
	binary.BigEndian.PutUint64(b[1:], uint64(m.size))  //nolint:gosec // a size
	binary.BigEndian.PutUint64(b[9:], uint64(m.piece)) //nolint:gosec // a size
	copy(b[17:], m.sum[:])
	return append(b, m.id...)
}

// readToken reads a token; false for one that this driver did not make.
func readToken(b []byte) (multipart, bool) {
	if len(b) <= tokenHead || b[0] != 1 {
		return multipart{}, false
	}
	m := multipart{
		size:  int64(binary.BigEndian.Uint64(b[1:])), //nolint:gosec // judged below
		piece: int64(binary.BigEndian.Uint64(b[9:])), //nolint:gosec // judged below
		sum:   [32]byte(b[17:49]),
		id:    string(b[tokenHead:]),
	}
	if m.size <= 0 || m.piece < PartMin || m.piece > PartMax || (m.size-1)/m.piece >= largefile.MaxPieces {
		return multipart{}, false
	}
	return m, true
}

func (m multipart) pieces() int { return int((m.size-1)/m.piece + 1) }

func (m multipart) sizeOf(number int) int64 {
	return min(m.piece, m.size-int64(number-1)*m.piece)
}

// noUpload says whether S3 answered that there is no upload of that id.
func noUpload(err error) bool { return code(err) == "NoSuchUpload" }

// part is a part as S3 keeps it, when it counts.
type kept struct {
	sum  [32]byte
	etag string
}

// parts are the parts of an upload that count: with a checksum, and with the size of their place.
func (d *Driver) parts(ctx context.Context, api PartsAPI, key *string, m multipart) (map[int]kept, error) {
	in := &awss3.ListPartsInput{Bucket: aws.String(d.o.Bucket), Key: key, UploadId: aws.String(m.id)}
	found := map[int]kept{}
	for {
		out, err := api.ListParts(ctx, in)
		switch {
		case noUpload(err):
			return nil, largefile.ErrNoUpload
		case err != nil:
			return nil, d.failPart("ListParts", rightList, err)
		}
		for _, p := range out.Parts {
			n := int(aws.ToInt32(p.PartNumber))
			sum, err := base64.StdEncoding.DecodeString(aws.ToString(p.ChecksumSHA256))
			if err != nil || len(sum) != 32 || n < 1 || n > m.pieces() || aws.ToInt64(p.Size) != m.sizeOf(n) {
				continue
			}
			found[n] = kept{sum: [32]byte(sum), etag: aws.ToString(p.ETag)}
		}
		if !aws.ToBool(out.IsTruncated) {
			return found, nil
		}
		if out.NextPartNumberMarker == nil || aws.ToString(out.NextPartNumberMarker) == aws.ToString(in.PartNumberMarker) {
			return nil, why("the listing of parts does not go on")
		}
		in.PartNumberMarker = out.NextPartNumberMarker
	}
}

// Begin goes on with the upload of the token when S3 still has it, or starts one.
func (d *Driver) Begin(ctx context.Context, f largefile.File, pieceBytes int64, token []byte) ([]byte, []largefile.Held, error) {
	api, ok := d.o.S3.(PartsAPI)
	if !ok {
		return nil, nil, why("the S3 client has no upload in parts")
	}
	key, err := d.key(f.Path)
	if err != nil {
		return nil, nil, err
	}
	// The condition of CompleteMultipartUpload decides; a name that is taken is said before the bytes are sent.
	if _, err := d.head(ctx, key, ""); err == nil {
		return nil, nil, largefile.ErrTaken
	}
	if m, ok := readToken(token); ok && m.size == f.Size && m.piece == pieceBytes && m.sum == f.SHA256 {
		found, err := d.parts(ctx, api, key, m)
		switch {
		case err == nil:
			var held []largefile.Held
			for n := 1; n <= m.pieces(); n++ {
				if p, ok := found[n]; ok {
					held = append(held, largefile.Held{Number: n, SHA256: p.sum})
				}
			}
			return token, held, nil
		case !errors.Is(err, largefile.ErrNoUpload):
			return nil, nil, err
		}
	}
	in := &awss3.CreateMultipartUploadInput{Bucket: aws.String(d.o.Bucket), Key: key, ChecksumAlgorithm: types.ChecksumAlgorithmSha256}
	if d.o.SSEKMSKeyID != "" {
		in.ServerSideEncryption = types.ServerSideEncryptionAwsKms
		in.SSEKMSKeyId = aws.String(d.o.SSEKMSKeyID)
	}
	out, err := api.CreateMultipartUpload(ctx, in)
	if err != nil {
		return nil, nil, d.failPart("CreateMultipartUpload", rightPut, err)
	}
	m := multipart{size: f.Size, piece: pieceBytes, sum: f.SHA256, id: aws.ToString(out.UploadId)}
	if m.id == "" || tokenHead+len(m.id) > largefile.TokenMax {
		return nil, nil, why("the upload id is not one the port can carry")
	}
	return m.token(), nil, nil
}

// upload reads a token for a call about path.
func (d *Driver) upload(path string, token []byte) (PartsAPI, *string, multipart, error) {
	api, ok := d.o.S3.(PartsAPI)
	if !ok {
		return nil, nil, multipart{}, why("the S3 client has no upload in parts")
	}
	key, err := d.key(path)
	if err != nil {
		return nil, nil, multipart{}, err
	}
	m, ok := readToken(token)
	if !ok {
		return nil, nil, multipart{}, largefile.ErrNoUpload
	}
	return api, key, m, nil
}

// Part is one UploadPart with the SHA-256 of the piece, so that S3 refuses bytes that do not have it. The body is passed through.
func (d *Driver) Part(ctx context.Context, path string, token []byte, number int, size int64, sum [32]byte, body io.Reader) error {
	api, key, m, err := d.upload(path, token)
	if err != nil {
		return err
	}
	if number < 1 || number > m.pieces() || size != m.sizeOf(number) {
		return largefile.ErrDigest
	}
	_, err = api.UploadPart(ctx, &awss3.UploadPartInput{
		Bucket: aws.String(d.o.Bucket), Key: key, UploadId: aws.String(m.id), PartNumber: aws.Int32(int32(number)), //nolint:gosec // at most 10,000
		Body: body, ContentLength: aws.Int64(size),
		ChecksumAlgorithm: types.ChecksumAlgorithmSha256, ChecksumSHA256: aws.String(base64.StdEncoding.EncodeToString(sum[:])),
	}, once)
	switch {
	case err == nil:
		return nil
	case noUpload(err):
		return largefile.ErrNoUpload
	case code(err) == "BadDigest":
		return largefile.ErrDigest
	}
	return d.failPart("UploadPart", rightPut, err)
}

// Commit is CompleteMultipartUpload with If-None-Match: *, the size of the object and the checksum of each part. S3 cannot check
// the SHA-256 of the whole: whole is false.
func (d *Driver) Commit(ctx context.Context, path string, token []byte, pieces [][32]byte) (bool, error) {
	api, key, m, err := d.upload(path, token)
	if err != nil {
		return false, err
	}
	found, err := d.parts(ctx, api, key, m)
	if err != nil {
		return false, err
	}
	if len(pieces) != m.pieces() {
		return false, largefile.ErrDigest
	}
	done := &types.CompletedMultipartUpload{}
	for i, want := range pieces {
		p, ok := found[i+1]
		if !ok || p.sum != want {
			return false, largefile.ErrDigest
		}
		done.Parts = append(done.Parts, types.CompletedPart{
			PartNumber: aws.Int32(int32(i + 1)), ETag: aws.String(p.etag),
			ChecksumSHA256: aws.String(base64.StdEncoding.EncodeToString(want[:])),
		})
	}
	_, err = api.CompleteMultipartUpload(ctx, &awss3.CompleteMultipartUploadInput{
		Bucket: aws.String(d.o.Bucket), Key: key, UploadId: aws.String(m.id), MultipartUpload: done,
		IfNoneMatch: aws.String("*"), MpuObjectSize: aws.Int64(m.size),
	}, oneAttempt)
	if err == nil {
		return false, nil
	}
	// The code decides, whatever the status: S3 may answer a completion with status 200 and an error in the body.
	switch code(err) {
	case "PreconditionFailed":
		return false, largefile.ErrTaken
	case "NoSuchUpload":
		return false, largefile.ErrNoUpload
	case "ConditionalRequestConflict", "InvalidPart", "InvalidPartOrder", "EntityTooSmall":
		// Sent again as it is, it would be refused again: S3 asks for a new upload. This one is ended as well as the rights and
		// the store let it; the answer is the same when they do not, else the sender would keep a token of no use.
		if err := d.abort(ctx, api, key, m); err != nil {
			d.logger().Warn("an upload that was refused for good was not aborted", "cause", largefile.Cause(err))
		}
		return false, largefile.ErrNoUpload
	}
	if status(err) == http.StatusPreconditionFailed {
		return false, largefile.ErrTaken
	}
	// Anything else, OperationAborted among it, is tried again with the same upload.
	return false, d.failPart("CompleteMultipartUpload", rightPut, err)
}

// abortTries is how often an abort is sent while parts are still listed.
const abortTries = 3

// Abort is AbortMultipartUpload. An upload that is completed has no parts left to abort, and its object stays.
func (d *Driver) Abort(ctx context.Context, path string, token []byte) error {
	api, key, m, err := d.upload(path, token)
	if err != nil {
		return err
	}
	return d.abort(ctx, api, key, m)
}

// abort ends an upload. A part that was on its way may land after it, so the parts are listed afterwards, and the abort is sent
// again while there are some.
func (d *Driver) abort(ctx context.Context, api PartsAPI, key *string, m multipart) error {
	for range abortTries {
		_, err := api.AbortMultipartUpload(ctx, &awss3.AbortMultipartUploadInput{Bucket: aws.String(d.o.Bucket), Key: key, UploadId: aws.String(m.id)})
		if err != nil && !noUpload(err) {
			return d.failPart("AbortMultipartUpload", rightAbort, err)
		}
		// The listing decides, also after an abort that found no upload.
		out, err := api.ListParts(ctx, &awss3.ListPartsInput{Bucket: aws.String(d.o.Bucket), Key: key, UploadId: aws.String(m.id), MaxParts: aws.Int32(1)})
		switch {
		case noUpload(err):
			return nil
		case err != nil:
			return d.failPart("ListParts", rightList, err)
		case len(out.Parts) == 0:
			return nil
		}
	}
	return why("parts of an aborted upload are still listed")
}
