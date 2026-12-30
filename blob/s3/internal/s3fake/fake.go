// Package s3fake is an in-process fake of the part of S3 the S3 drivers call (blob/s3 and, through cmd/s3server, largefile/s3), for
// their tests and conformance runs: PutObject with If-None-Match: * and If-Match, GetObject (also of a range), HeadObject and
// ListObjectsV2 (with encoding-type=url), on path-style URLs (/bucket/key), the calls of versions.go: versions, deletes and
// the locks of an object, and those of multipart.go. Objects are kept in memory. The ETag is the MD5 of the bytes, quoted, as S3 answers for an object written in one part without KMS; an object written with
// SSE-KMS gets an ETag that is not the MD5 of its bytes, as on S3. A PutObject whose x-amz-checksum-sha256 is not that of its body is
// refused, and a bucket can be made to require a checksum, as one with a default retention of S3 Object Lock does (RequireChecksum); no
// default retention is applied. The fake records the server-side encryption headers of each write (Encryption) and answers them back; it encrypts
// nothing and calls no KMS. It checks no signature. A test can lose the answer to a write the fake made (AfterPut), as a network or a
// server that fails after S3 committed, and take a bucket away (DeleteBucket). It can be a server without versions (NoVersions).
package s3fake

import (
	"crypto/md5" //nolint:gosec // S3's own ETag of a single-part object, not a security function
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Fake is an S3 of one or more buckets in memory. The zero value is not usable: call New.
type Fake struct {
	mu      sync.Mutex
	buckets map[string]map[string]object
	// BeforePut, when set, runs inside a PutObject after its conditions were checked and before the write, with the lock released: a
	// test makes a second write race the first there.
	BeforePut func(bucket, key string)
	// AfterPut, when set, runs after a PutObject wrote, with the lock released, and says what becomes of its answer: a test loses the
	// answer to a write that was made there.
	AfterPut    func(bucket, key string) Loss
	puts        int
	putRequests int
	locked      map[string]bool // the buckets that require a checksum of a PutObject
	// history holds, of each bucket with versions, every version of each key, the newest first (versions.go).
	history   map[string]map[string][]*version
	suspended map[string]bool // the buckets whose versioning is suspended
	nextID    int
	// NoVersions, set before the fake serves, makes it a server without versions: the calls about versions and the locks of a
	// version are 501 NotImplemented.
	NoVersions bool
	uploads    map[string]*upload // the multipart uploads that are open, by id (multipart.go)
	// PartsPage, when above 0, is the most parts of one answer of ListParts.
	PartsPage int
}

// RequireChecksum makes bucket refuse a PutObject that carries neither Content-MD5 nor an x-amz-checksum- header, as S3 does for a bucket
// with a default retention of Object Lock.
func (f *Fake) RequireChecksum(bucket string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.locked == nil {
		f.locked = map[string]bool{}
	}
	f.locked[bucket] = true
}

// hasChecksum says whether the request carries a checksum of its body in a header.
func hasChecksum(h http.Header) bool {
	if h.Get("Content-Md5") != "" {
		return true
	}
	for name := range h {
		if strings.HasPrefix(name, "X-Amz-Checksum-") && name != "X-Amz-Checksum-Algorithm" {
			return true
		}
	}
	return false
}

// Loss is what becomes of the answer to a PutObject that wrote (Fake.AfterPut).
type Loss int

const (
	// Answered is no loss: the answer goes back.
	Answered Loss = iota
	// Failed keeps the object written and answers 500 InternalError, as a server (or a proxy in front of it) that fails after the
	// commit answers.
	Failed
	// Dropped keeps the object written and closes the connection with no answer, as a network that loses it.
	Dropped
)

// New makes a fake that holds the named buckets, empty.
func New(buckets ...string) *Fake {
	f := &Fake{buckets: map[string]map[string]object{}}
	for _, b := range buckets {
		f.buckets[b] = map[string]object{}
	}
	return f
}

// object is what the fake keeps of one object: its bytes, its ETag and the encryption its write asked for.
type object struct {
	data   []byte
	etag   string
	sse    string // the x-amz-server-side-encryption header of the write: "", "AES256" or "aws:kms"
	kmsKey string // its x-amz-server-side-encryption-aws-kms-key-id header
	sha256 string // the x-amz-checksum-sha256 of the write, checked then
	at     time.Time
}

// Headers of the server-side encryption of a PutObject, as S3 names them.
const (
	HeaderSSE       = "X-Amz-Server-Side-Encryption"
	HeaderSSEKMSKey = "X-Amz-Server-Side-Encryption-Aws-Kms-Key-Id"
)

// Encryption is what the write of the object at key sent in the server-side encryption headers: sse is the encryption it asked for
// (empty: none) and kmsKey the KMS key it named (empty: none); found is false for no object.
func (f *Fake) Encryption(bucket, key string) (sse, kmsKey string, found bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o, ok := f.buckets[bucket][key]
	return o.sse, o.kmsKey, ok
}

// Puts is the number of PutObject calls that wrote.
func (f *Fake) Puts() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.puts
}

// PutRequests is the number of PutObject requests that reached the fake, whether they wrote or not: each attempt of a client counts.
func (f *Fake) PutRequests() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.putRequests
}

// Delete removes the object at key and all its versions, if any (a test's fixture: it asks no lock).
func (f *Fake) Delete(bucket, key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.buckets[bucket], key)
	delete(f.history[bucket], key)
}

// DeleteBucket removes a bucket and its objects: every later call on it is 404 NoSuchBucket.
func (f *Fake) DeleteBucket(bucket string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.buckets, bucket)
}

// Object is the bytes at key, and whether there are any.
func (f *Fake) Object(bucket, key string) ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o, ok := f.buckets[bucket][key]
	return o.data, ok
}

// Set writes an object with no condition (a test's fixture).
func (f *Fake) Set(bucket, key string, data []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	o := object{data: data, etag: etag(data), at: time.Now()}
	f.buckets[bucket][key] = o
	f.keep(bucket, key, o, false)
}

func etag(d []byte) string {
	sum := md5.Sum(d) //nolint:gosec // see the import
	return `"` + hex.EncodeToString(sum[:]) + `"`
}

// kmsETag is the ETag of an object written with SSE-KMS: not the MD5 of its bytes, as on S3.
func kmsETag(d []byte, key string) string {
	return etag(append([]byte("aws:kms\x00"+key+"\x00"), d...))
}

type s3error struct {
	XMLName xml.Name `xml:"Error"`
	Code    string   `xml:"Code"`
	Message string   `xml:"Message"`
}

func fail(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_ = xml.NewEncoder(w).Encode(s3error{Code: code, Message: code})
}

// ServeHTTP answers the calls of the driver.
func (f *Fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.EscapedPath(), "/")
	bucketName, rawKey, _ := strings.Cut(path, "/")
	key, err := url.PathUnescape(rawKey)
	if err != nil {
		fail(w, http.StatusBadRequest, "InvalidURI")
		return
	}
	f.mu.Lock()
	_, ok := f.buckets[bucketName]
	f.mu.Unlock()
	if !ok {
		fail(w, http.StatusNotFound, "NoSuchBucket")
		return
	}
	if f.multipart(w, r, bucketName, key) || f.extra(w, r, bucketName, key) {
		return
	}
	switch {
	case r.Method == http.MethodPut && key != "":
		f.put(w, r, bucketName, key)
	case (r.Method == http.MethodGet || r.Method == http.MethodHead) && key != "":
		f.get(w, r, bucketName, key)
	case r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2":
		f.list(w, r, bucketName)
	default:
		fail(w, http.StatusNotImplemented, "NotImplemented")
	}
}

func (f *Fake) check(bucket, key, ifNoneMatch, ifMatch string) (int, string) {
	objects, ok := f.buckets[bucket]
	if !ok {
		return http.StatusNotFound, "NoSuchBucket" // taken away between the request's arrival and its write
	}
	old, exists := objects[key]
	switch {
	case ifNoneMatch == "*" && exists:
		return http.StatusPreconditionFailed, "PreconditionFailed"
	case ifNoneMatch != "" && ifNoneMatch != "*":
		return http.StatusNotImplemented, "NotImplemented"
	case ifMatch != "" && !exists:
		return http.StatusNotFound, "NoSuchKey"
	case ifMatch != "" && old.etag != ifMatch:
		return http.StatusPreconditionFailed, "PreconditionFailed"
	}
	return 0, ""
}

func (f *Fake) put(w http.ResponseWriter, r *http.Request, bucket, key string) {
	data, err := io.ReadAll(r.Body)
	if err != nil {
		fail(w, http.StatusBadRequest, "IncompleteBody")
		return
	}
	if r.Header.Get("Content-Encoding") == "aws-chunked" || strings.HasPrefix(r.Header.Get("X-Amz-Content-Sha256"), "STREAMING-") {
		fail(w, http.StatusNotImplemented, "NotImplemented") // the client must send the body plain (checksums when required)
		return
	}
	if want := r.Header.Get("X-Amz-Checksum-Sha256"); want != "" {
		if sum := sha256.Sum256(data); want != base64.StdEncoding.EncodeToString(sum[:]) {
			fail(w, http.StatusBadRequest, "BadDigest")
			return
		}
	}
	f.mu.Lock()
	locked := f.locked[bucket]
	f.mu.Unlock()
	if locked && !hasChecksum(r.Header) {
		fail(w, http.StatusBadRequest, "InvalidRequest")
		return
	}
	o := object{
		data: data, etag: etag(data), sse: r.Header.Get(HeaderSSE), kmsKey: r.Header.Get(HeaderSSEKMSKey),
		sha256: r.Header.Get("X-Amz-Checksum-Sha256"), at: time.Now(),
	}
	switch {
	case o.sse == "aws:kms":
		o.etag = kmsETag(data, o.kmsKey)
	case o.sse != "" && o.sse != "AES256", o.kmsKey != "":
		fail(w, http.StatusBadRequest, "InvalidArgument") // S3 refuses an unknown algorithm, and a KMS key without aws:kms
		return
	}
	ifNoneMatch, ifMatch := r.Header.Get("If-None-Match"), r.Header.Get("If-Match")
	f.mu.Lock()
	f.putRequests++
	status, code := f.check(bucket, key, ifNoneMatch, ifMatch)
	hook := f.BeforePut
	f.mu.Unlock()
	if status != 0 {
		fail(w, status, code)
		return
	}
	if hook != nil {
		hook(bucket, key)
	}
	f.mu.Lock()
	// The conditions hold again at the write: S3 makes the check and the write one step.
	if status, code := f.check(bucket, key, ifNoneMatch, ifMatch); status != 0 {
		f.mu.Unlock()
		fail(w, status, code)
		return
	}
	f.buckets[bucket][key] = o
	f.keep(bucket, key, o, false)
	f.puts++
	after := f.AfterPut
	f.mu.Unlock()
	loss := Answered
	if after != nil {
		loss = after(bucket, key)
	}
	switch loss {
	case Failed:
		fail(w, http.StatusInternalServerError, "InternalError")
	case Dropped:
		// Nothing was written to the response: the server closes the connection, and the client reads no answer.
		panic(http.ErrAbortHandler)
	default:
		o.answer(w)
		w.WriteHeader(http.StatusOK)
	}
}

// get answers GetObject and HeadObject.
func (f *Fake) get(w http.ResponseWriter, r *http.Request, bucket, key string) {
	f.mu.Lock()
	o, ok := f.buckets[bucket][key]
	versions := f.history[bucket][key]
	f.mu.Unlock()
	// In a bucket with versions S3 names the newest one, and says when it is a delete marker.
	if len(versions) != 0 {
		versionHeaders(w, versions[0])
	}
	if !ok {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusNotFound) // no body, so no code
			return
		}
		fail(w, http.StatusNotFound, "NoSuchKey")
		return
	}
	data, status := o.data, http.StatusOK
	if spec := r.Header.Get("Range"); spec != "" && r.Method == http.MethodGet {
		from, to, ok := rangeOf(spec, len(o.data))
		if !ok {
			fail(w, http.StatusRequestedRangeNotSatisfiable, "InvalidRange")
			return
		}
		data, status = o.data[from:to], http.StatusPartialContent
		w.Header().Set("Content-Range", "bytes "+strconv.Itoa(from)+"-"+strconv.Itoa(to-1)+"/"+strconv.Itoa(len(o.data)))
	}
	o.answer(w)
	if !o.at.IsZero() {
		w.Header().Set("Last-Modified", o.at.UTC().Format(http.TimeFormat))
	}
	if o.sha256 != "" && r.Header.Get("X-Amz-Checksum-Mode") == "ENABLED" {
		w.Header().Set("X-Amz-Checksum-Sha256", o.sha256)
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(status)
	if r.Method == http.MethodGet {
		_, _ = w.Write(data)
	}
}

// rangeOf reads "bytes=a-b" and "bytes=a-" of an object of size bytes; false is a range that starts at or past its end.
func rangeOf(spec string, size int) (from, to int, ok bool) {
	a, b, cut := strings.Cut(strings.TrimPrefix(spec, "bytes="), "-")
	from, err := strconv.Atoi(a)
	if !cut || err != nil || from < 0 || from >= size {
		return 0, 0, false
	}
	to = size
	if b != "" {
		last, err := strconv.Atoi(b)
		if err != nil || last < from {
			return 0, 0, false
		}
		if last < size-1 {
			to = last + 1
		}
	}
	return from, to, true
}

// answer sets the headers S3 answers about an object: its ETag and its encryption.
func (o object) answer(w http.ResponseWriter) {
	w.Header().Set("ETag", o.etag)
	if o.sse != "" {
		w.Header().Set(HeaderSSE, o.sse)
	}
	if o.kmsKey != "" {
		w.Header().Set(HeaderSSEKMSKey, o.kmsKey)
	}
}

type listResult struct {
	XMLName               xml.Name  `xml:"ListBucketResult"`
	Name                  string    `xml:"Name"`
	Prefix                string    `xml:"Prefix"`
	StartAfter            string    `xml:"StartAfter,omitempty"`
	EncodingType          string    `xml:"EncodingType,omitempty"`
	KeyCount              int       `xml:"KeyCount"`
	MaxKeys               int       `xml:"MaxKeys"`
	IsTruncated           bool      `xml:"IsTruncated"`
	Contents              []content `xml:"Contents"`
	NextContinuationToken string    `xml:"NextContinuationToken,omitempty"`
}

type content struct {
	Key          string `xml:"Key"`
	ETag         string `xml:"ETag"`
	Size         int    `xml:"Size"`
	LastModified string `xml:"LastModified,omitempty"`
}

func (f *Fake) list(w http.ResponseWriter, r *http.Request, bucket string) {
	q := r.URL.Query()
	prefix, after := q.Get("prefix"), q.Get("start-after")
	if t := q.Get("continuation-token"); t != "" {
		after = t
	}
	maxKeys := 1000
	if m := q.Get("max-keys"); m != "" {
		n, err := strconv.Atoi(m)
		if err != nil || n < 0 {
			fail(w, http.StatusBadRequest, "InvalidArgument")
			return
		}
		maxKeys = min(n, 1000)
	}
	f.mu.Lock()
	var keys []string
	for k := range f.buckets[bucket] {
		if strings.HasPrefix(k, prefix) && k > after {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	// With encoding-type=url S3 encodes the keys, the prefix, start-after (and a delimiter), not the continuation tokens, which are its
	// own opaque strings. A space is "+" and "/" stays itself. Without it, a character XML 1.0 cannot carry comes out as U+FFFD.
	encode := func(s string) string { return s }
	encodingType := q.Get("encoding-type")
	if encodingType == "url" {
		encode = func(s string) string { return strings.ReplaceAll(url.QueryEscape(s), "%2F", "/") }
	}
	res := listResult{Name: bucket, Prefix: encode(prefix), StartAfter: encode(q.Get("start-after")), EncodingType: encodingType, MaxKeys: maxKeys}
	switch {
	case maxKeys == 0:
		res.IsTruncated = len(keys) > 0
		res.NextContinuationToken = after
		keys = nil
	case len(keys) > maxKeys:
		res.IsTruncated = true
		keys = keys[:maxKeys]
		res.NextContinuationToken = keys[len(keys)-1]
	}
	for _, k := range keys {
		o := f.buckets[bucket][k]
		c := content{Key: encode(k), ETag: o.etag, Size: len(o.data)}
		if !o.at.IsZero() {
			c.LastModified = o.at.UTC().Format("2006-01-02T15:04:05.000Z")
		}
		res.Contents = append(res.Contents, c)
	}
	f.mu.Unlock()
	res.KeyCount = len(res.Contents)
	w.Header().Set("Content-Type", "application/xml")
	_, _ = io.WriteString(w, xml.Header)
	_ = xml.NewEncoder(w).Encode(res)
}
