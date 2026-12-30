package s3_test

// What the upload in pieces must not do, one test for each guard.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"atoom.id/largefile"
	"atoom.id/largefile/conformance"
	largefilev1alpha1 "atoom.id/largefile/gen/atoom/largefile/v1alpha1"
	"atoom.id/largefile/s3"
)

func maxUpload(t *testing.T, c largefile.Client) (pieces int, bytes uint64) {
	t.Helper()
	res, err := c.Capabilities(context.Background(), connect.NewRequest(&largefilev1alpha1.CapabilitiesRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	return int(res.Msg.GetMaxPieces()), res.Msg.GetMaxUploadBytes()
}

func beginAt(t *testing.T, c largefile.Client, s largefile.Sums, token []byte) ([]byte, []int) {
	t.Helper()
	res, err := c.Begin(context.Background(), connect.NewRequest(&largefilev1alpha1.BeginRequest{
		Path: "d/a", Size: uint64(s.Size), Sha256: s.SHA256[:], PieceBytes: uint64(s.PieceBytes), Token: token, //nolint:gosec // sizes
	}))
	if err != nil {
		t.Fatal(err)
	}
	var held []int
	for _, h := range res.Msg.GetHeld() {
		held = append(held, int(h.GetNumber()))
	}
	return res.Msg.GetToken(), held
}

// A host that bounds its files and says nothing of uploads in pieces bounds both.
func TestMaxFileBytesBoundsAnUploadToo(t *testing.T) {
	r := start(t)
	for name, c := range map[string]struct {
		o    s3.Options
		want uint64
	}{
		"one bound":   {s3.Options{MaxFileBytes: 1 << 20}, 1 << 20},
		"both bounds": {s3.Options{MaxFileBytes: 1 << 20, MaxUploadBytes: 1 << 30}, 1 << 30},
		"none":        {s3.Options{}, s3.UploadMax},
	} {
		c.o.S3, c.o.Bucket = r.client, bucket
		_, client := driver(t, c.o)
		if _, got := maxUpload(t, client); got != c.want {
			t.Errorf("%s: %d, want %d", name, got, c.want)
		}
	}
}

// A store with no versions is one that may not honour the condition of a completion: pieces are off there until a host says so.
func TestPiecesAreASetting(t *testing.T) {
	for settings, on := range map[string]bool{
		`{"bucket":"b"}`:                                  true,
		`{"bucket":"b","pieces":false}`:                   false,
		`{"bucket":"b","unversioned":true}`:               false,
		`{"bucket":"b","unversioned":true,"pieces":true}`: true,
	} {
		var s s3.Settings
		d := json.NewDecoder(strings.NewReader(settings))
		d.DisallowUnknownFields()
		if err := d.Decode(&s); err != nil {
			t.Errorf("%s: %v", settings, err)
			continue
		}
		drv, err := s3.Open(aws.Config{Region: "us-east-1"}, s, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := drv.PieceLimits().Count > 0; got != on {
			t.Errorf("%s: pieces %v", settings, got)
		}
	}
}

// A delete of the key while an upload runs: S3 refuses its completion, and the upload starts anew.
func TestADeleteDuringAnUploadStartsAnew(t *testing.T) {
	r := start(t)
	_, c := driver(t, s3.Options{S3: r.client, Bucket: bucket, Logger: slog.New(slog.DiscardHandler)})
	data, s := parted()
	var token []byte
	_, err := largefile.PutPieces(context.Background(), c, "d/a", s, bytes.NewReader(data), largefile.PiecesOptions{
		Begun: func(_ context.Context, b []byte) error { token = b; return nil },
		BeforeCommit: func(ctx context.Context) error {
			key := aws.String("d/a")
			if _, err := r.client.PutObject(ctx, &awss3.PutObjectInput{Bucket: aws.String(bucket), Key: key, Body: strings.NewReader("x")}); err != nil {
				return err
			}
			_, err := r.client.DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: aws.String(bucket), Key: key})
			return err
		},
	})
	if !largefile.Refused(err, "absent") {
		t.Fatalf("a commit after a delete: %v", err)
	}
	if _, err := sendPieces(c, data, s, &token); err != nil {
		t.Errorf("anew: %v", err)
	}
}

// S3 may answer a completion that ran beside another write with 409, and the caller hears absent: the kit takes that for a loser
// of a race, which hears taken when it asks again.
func TestTheKitTakesALoserThatIsAbsent(t *testing.T) {
	r := start(t)
	_, c := driver(t, s3.Options{S3: r.client, Bucket: bucket, Logger: slog.New(slog.DiscardHandler)})
	race := fmt.Sprintf("/%02d/a", slices.Index(conformance.Cases(), "of_many_commits_of_one_name_exactly_one_wins"))
	r.watch(func(call string, w http.ResponseWriter, req *http.Request) bool {
		if call != "complete" || !strings.HasSuffix(req.URL.Path, race) {
			return false
		}
		s3Error(w, http.StatusConflict, "ConditionalRequestConflict")
		return true
	})
	for _, res := range conformance.Run(context.Background(), c, conformance.Options{}) {
		if res.Err != nil {
			t.Errorf("%s: %v", res.Name, res.Err)
		}
	}
}

// Parts that were on the way may outlive an abort: the parts are listed after it, and it is sent again, three times at most.
func TestAnAbortIsSentAgainWhileThePartsAreListed(t *testing.T) {
	for name, c := range map[string]struct {
		listed int // the listings after an abort that still show a part
		calls  []string
		reason string
	}{
		"gone at once": {0, []string{"abort", "list"}, ""},
		"once more":    {1, []string{"abort", "list", "abort", "list"}, ""},
		"never gone":   {9, []string{"abort", "list", "abort", "list", "abort", "list"}, "engine"},
	} {
		t.Run(name, func(t *testing.T) {
			r := start(t)
			_, client := driver(t, s3.Options{S3: r.client, Bucket: bucket, Logger: slog.New(slog.DiscardHandler)})
			_, s := parted()
			token, _ := beginAt(t, client, s, nil)
			left := c.listed
			seen := r.watch(func(call string, w http.ResponseWriter, _ *http.Request) bool {
				if call != "list" || left == 0 {
					return false
				}
				left--
				w.Header().Set("Content-Type", "application/xml")
				_, _ = w.Write([]byte("<ListPartsResult><Part><PartNumber>1</PartNumber><Size>1</Size></Part></ListPartsResult>"))
				return true
			})
			_, err := client.Abort(context.Background(), connect.NewRequest(&largefilev1alpha1.AbortRequest{Path: "d/a", Token: token}))
			if (c.reason == "") != (err == nil) || c.reason != "" && !largefile.Refused(err, c.reason) {
				t.Errorf("abort: %v", err)
			}
			if got := callsOf(seen()); !slices.Equal(got, c.calls) {
				t.Errorf("the calls: %v, want %v", got, c.calls)
			}
		})
	}
}

// A listing after an abort that fails does not say that the parts are gone.
func TestAFailedListingAfterAnAbortIsSaid(t *testing.T) {
	r := start(t)
	_, c := driver(t, s3.Options{S3: r.client, Bucket: bucket, Logger: slog.New(slog.DiscardHandler)})
	_, s := parted()
	token, _ := beginAt(t, c, s, nil)
	r.watch(func(call string, w http.ResponseWriter, _ *http.Request) bool {
		if call != "list" {
			return false
		}
		s3Error(w, http.StatusInternalServerError, "InternalError")
		return true
	})
	_, err := c.Abort(context.Background(), connect.NewRequest(&largefilev1alpha1.AbortRequest{Path: "d/a", Token: token}))
	if !largefile.Refused(err, "engine") {
		t.Errorf("abort: %v", err)
	}
}

// An upload that S3 refuses for good is absent for its token also when the role may not abort it, so that the sender begins
// anew.
func TestARefusedCompletionThatCannotBeAbortedStartsAnew(t *testing.T) {
	data, s := parted()
	r := start(t)
	log := &bytes.Buffer{}
	_, c := driver(t, s3.Options{S3: r.client, Bucket: bucket, Logger: slog.New(slog.NewTextHandler(log, nil))})
	first := ""
	r.watch(func(call string, w http.ResponseWriter, req *http.Request) bool {
		id := req.URL.Query().Get("uploadId")
		switch {
		case call == "complete" && (first == "" || first == id): // only the first upload is in conflict
			first = id
			s3Error(w, http.StatusConflict, "ConditionalRequestConflict")
		case call == "abort":
			s3Error(w, http.StatusForbidden, "AccessDenied")
		default:
			return false
		}
		return true
	})
	var token []byte
	if _, err := sendPieces(c, data, s, &token); !largefile.Refused(err, "absent") {
		t.Fatalf("the first try: %v", err)
	}
	if !strings.Contains(log.String(), "was not aborted") {
		t.Errorf("the log: %s", log.String())
	}
	token = nil // the sender forgets the token of an upload that is absent
	if _, err := sendPieces(c, data, s, &token); err != nil {
		t.Errorf("the next try: %v", err)
	}
}

// A call of an upload that the store refuses names, once, the right that the driver may lack.
func TestALostRightOfAnUploadIsNamed(t *testing.T) {
	data, s := parted()
	const put = `"s3:PutObject, or kms:Decrypt with a KMS key"`
	for call, right := range map[string]string{
		"create": put, "part 1": put, "complete": put,
		"list": "s3:ListMultipartUploadParts", "abort": "s3:AbortMultipartUpload",
	} {
		t.Run(call, func(t *testing.T) {
			r := start(t)
			log := &bytes.Buffer{}
			_, c := driver(t, s3.Options{S3: r.client, Bucket: bucket, Logger: slog.New(slog.NewTextHandler(log, nil))})
			r.watch(func(got string, w http.ResponseWriter, _ *http.Request) bool {
				if got != call {
					return false
				}
				s3Error(w, http.StatusForbidden, "AccessDenied")
				return true
			})
			var token []byte
			if call == "abort" {
				token, _ = beginAt(t, c, s, nil)
			}
			// Twice: the right is named once.
			for range 2 {
				var err error
				if call == "abort" {
					_, err = c.Abort(context.Background(), connect.NewRequest(&largefilev1alpha1.AbortRequest{Path: "d/a", Token: token}))
				} else {
					_, err = sendPieces(c, data, s, &token)
				}
				if !largefile.Refused(err, "rule") {
					t.Fatalf("%v", err)
				}
			}
			if n := strings.Count(log.String(), "right="+right); n != 1 {
				t.Errorf("the right is named %d times: %s", n, log.String())
			}
		})
	}
}

// A part that S3 lists with another size than its place has is not held: it is sent again.
func TestAListedPartOfAnotherSizeIsNotHeld(t *testing.T) {
	r := start(t)
	_, c := driver(t, s3.Options{S3: r.client, Bucket: bucket})
	_, s := parted()
	token, _ := beginAt(t, c, s, nil)
	other := make([]byte, s3.PartMin+1)
	sum := sha256.Sum256(other)
	if _, err := r.client.UploadPart(context.Background(), &awss3.UploadPartInput{
		Bucket: aws.String(bucket), Key: aws.String("d/a"), UploadId: aws.String(string(token[49:])), PartNumber: aws.Int32(1),
		Body: bytes.NewReader(other), ChecksumAlgorithm: types.ChecksumAlgorithmSha256,
		ChecksumSHA256: aws.String(base64.StdEncoding.EncodeToString(sum[:])),
	}); err != nil {
		t.Fatal(err)
	}
	if _, held := beginAt(t, c, s, token); len(held) != 0 {
		t.Errorf("held %v", held)
	}
}
