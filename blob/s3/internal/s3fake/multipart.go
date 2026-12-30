package s3fake

// Multipart uploads, for the tests of a driver that sends in pieces (largefile/s3): CreateMultipartUpload, UploadPart, ListParts,
// CompleteMultipartUpload (with If-None-Match and x-amz-mp-object-size) and AbortMultipartUpload. A part whose
// x-amz-checksum-sha256 is not that of its bytes is refused, and every part but the last is at least 5 MiB, as on S3.

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/xml"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

const partMin = 5 << 20

type upload struct {
	bucket, key string
	sse, kmsKey string
	parts       map[int]object
	// deleted says that the key was deleted since the upload began.
	deleted bool
}

// deleted marks the uploads of a key that is deleted; the caller holds the lock.
func (f *Fake) deleted(bucket, key string) {
	for _, u := range f.uploads {
		if u.bucket == bucket && u.key == key {
			u.deleted = true
		}
	}
}

// Uploads is the number of uploads that are neither completed nor aborted.
func (f *Fake) Uploads() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.uploads)
}

// multipart answers the calls of this file, and says whether it did.
func (f *Fake) multipart(w http.ResponseWriter, r *http.Request, bucket, key string) bool {
	q := r.URL.Query()
	switch {
	case key == "":
		return false
	case r.Method == http.MethodPost && q.Has("uploads"):
		f.createUpload(w, r, bucket, key)
	case r.Method == http.MethodPut && q.Has("uploadId"):
		f.uploadPart(w, r, bucket, key)
	case r.Method == http.MethodGet && q.Has("uploadId"):
		f.listParts(w, r, bucket, key)
	case r.Method == http.MethodPost && q.Has("uploadId"):
		f.complete(w, r, bucket, key)
	case r.Method == http.MethodDelete && q.Has("uploadId"):
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.find(r, bucket, key) == nil {
			fail(w, http.StatusNotFound, "NoSuchUpload")
			return true
		}
		delete(f.uploads, q.Get("uploadId"))
		w.WriteHeader(http.StatusNoContent)
	default:
		return false
	}
	return true
}

// find is the upload of the request, or nil; the caller holds the lock.
func (f *Fake) find(r *http.Request, bucket, key string) *upload {
	u := f.uploads[r.URL.Query().Get("uploadId")]
	if u == nil || u.bucket != bucket || u.key != key {
		return nil
	}
	return u
}

func answerXML(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/xml")
	_, _ = io.WriteString(w, xml.Header)
	_ = xml.NewEncoder(w).Encode(v)
}

func (f *Fake) createUpload(w http.ResponseWriter, r *http.Request, bucket, key string) {
	f.mu.Lock()
	if f.uploads == nil {
		f.uploads = map[string]*upload{}
	}
	f.nextID++
	id := "upload." + strconv.Itoa(f.nextID) + "+x/y" // a driver passes it through as it is
	f.uploads[id] = &upload{bucket: bucket, key: key, sse: r.Header.Get(HeaderSSE), kmsKey: r.Header.Get(HeaderSSEKMSKey), parts: map[int]object{}}
	f.mu.Unlock()
	answerXML(w, struct {
		XMLName  xml.Name `xml:"InitiateMultipartUploadResult"`
		Bucket   string   `xml:"Bucket"`
		Key      string   `xml:"Key"`
		UploadID string   `xml:"UploadId"`
	}{Bucket: bucket, Key: key, UploadID: id})
}

func (f *Fake) uploadPart(w http.ResponseWriter, r *http.Request, bucket, key string) {
	data, err := io.ReadAll(r.Body)
	n, nerr := strconv.Atoi(r.URL.Query().Get("partNumber"))
	switch {
	case err != nil:
		fail(w, http.StatusBadRequest, "IncompleteBody")
		return
	case r.Header.Get("Content-Encoding") == "aws-chunked" || strings.HasPrefix(r.Header.Get("X-Amz-Content-Sha256"), "STREAMING-"):
		fail(w, http.StatusNotImplemented, "NotImplemented")
		return
	case nerr != nil || n < 1 || n > 10_000:
		fail(w, http.StatusBadRequest, "InvalidArgument")
		return
	}
	want := r.Header.Get("X-Amz-Checksum-Sha256")
	if sum := sha256.Sum256(data); want != "" && want != base64.StdEncoding.EncodeToString(sum[:]) {
		fail(w, http.StatusBadRequest, "BadDigest")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	u := f.find(r, bucket, key)
	if u == nil {
		fail(w, http.StatusNotFound, "NoSuchUpload")
		return
	}
	u.parts[n] = object{data: data, etag: etag(data), sha256: want}
	w.Header().Set("ETag", u.parts[n].etag)
	if want != "" {
		w.Header().Set("X-Amz-Checksum-Sha256", want)
	}
}

type listedPart struct {
	PartNumber     int    `xml:"PartNumber"`
	ETag           string `xml:"ETag"`
	Size           int    `xml:"Size"`
	ChecksumSHA256 string `xml:"ChecksumSHA256,omitempty"`
}

func (f *Fake) listParts(w http.ResponseWriter, r *http.Request, bucket, key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	u := f.find(r, bucket, key)
	if u == nil {
		fail(w, http.StatusNotFound, "NoSuchUpload")
		return
	}
	after, _ := strconv.Atoi(r.URL.Query().Get("part-number-marker"))
	most := 1000
	if m, err := strconv.Atoi(r.URL.Query().Get("max-parts")); err == nil && m > 0 && m < most {
		most = m
	}
	if f.PartsPage > 0 {
		most = min(most, f.PartsPage)
	}
	var numbers []int
	for n := range u.parts {
		if n > after {
			numbers = append(numbers, n)
		}
	}
	slices.Sort(numbers)
	res := struct {
		XMLName     xml.Name     `xml:"ListPartsResult"`
		IsTruncated bool         `xml:"IsTruncated"`
		Next        string       `xml:"NextPartNumberMarker,omitempty"`
		Parts       []listedPart `xml:"Part"`
	}{}
	if len(numbers) > most {
		numbers = numbers[:most]
		res.IsTruncated, res.Next = true, strconv.Itoa(numbers[len(numbers)-1])
	}
	for _, n := range numbers {
		p := u.parts[n]
		res.Parts = append(res.Parts, listedPart{PartNumber: n, ETag: p.etag, Size: len(p.data), ChecksumSHA256: p.sha256})
	}
	answerXML(w, res)
}

func (f *Fake) complete(w http.ResponseWriter, r *http.Request, bucket, key string) {
	var in struct {
		Parts []listedPart `xml:"Part"`
	}
	if err := xml.NewDecoder(r.Body).Decode(&in); err != nil || len(in.Parts) == 0 {
		fail(w, http.StatusBadRequest, "MalformedXML")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	u := f.find(r, bucket, key)
	if u == nil {
		fail(w, http.StatusNotFound, "NoSuchUpload")
		return
	}
	var data, sums bytes.Buffer
	for i, want := range in.Parts {
		p, ok := u.parts[want.PartNumber]
		switch {
		case !ok || p.etag != want.ETag || want.ChecksumSHA256 != "" && want.ChecksumSHA256 != p.sha256:
			fail(w, http.StatusBadRequest, "InvalidPart")
			return
		case i > 0 && want.PartNumber <= in.Parts[i-1].PartNumber:
			fail(w, http.StatusBadRequest, "InvalidPartOrder")
			return
		case i < len(in.Parts)-1 && len(p.data) < partMin:
			fail(w, http.StatusBadRequest, "EntityTooSmall")
			return
		}
		data.Write(p.data)
		sum := sha256.Sum256(p.data)
		sums.Write(sum[:])
	}
	if size := r.Header.Get("X-Amz-Mp-Object-Size"); size != "" && size != strconv.Itoa(data.Len()) {
		fail(w, http.StatusBadRequest, "InvalidRequest")
		return
	}
	// S3 refuses a conditional completion when a delete of the key succeeded after the upload began: it asks for a new upload.
	if u.deleted && (r.Header.Get("If-None-Match") != "" || r.Header.Get("If-Match") != "") {
		fail(w, http.StatusConflict, "ConditionalRequestConflict")
		return
	}
	if status, code := f.check(bucket, key, r.Header.Get("If-None-Match"), r.Header.Get("If-Match")); status != 0 {
		fail(w, status, code)
		return
	}
	composite := sha256.Sum256(sums.Bytes())
	o := object{
		data: data.Bytes(), etag: etag(data.Bytes()), sse: u.sse, kmsKey: u.kmsKey, at: time.Now(),
		sha256: base64.StdEncoding.EncodeToString(composite[:]) + "-" + strconv.Itoa(len(in.Parts)),
	}
	f.buckets[bucket][key] = o
	f.keep(bucket, key, o, false)
	delete(f.uploads, r.URL.Query().Get("uploadId"))
	o.answer(w)
	answerXML(w, struct {
		XMLName xml.Name `xml:"CompleteMultipartUploadResult"`
		Bucket  string   `xml:"Bucket"`
		Key     string   `xml:"Key"`
		ETag    string   `xml:"ETag"`
	}{Bucket: bucket, Key: key, ETag: o.etag})
}
