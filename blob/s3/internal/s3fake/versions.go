package s3fake

// Versions, deletes and the two locks of S3 Object Lock, for the tests of a driver that deletes (largefile/s3). The calls are
// those of S3: PutBucketVersioning, ListObjectVersions, DeleteObject with and without a versionId, and Put and Get of
// ObjectRetention and ObjectLegalHold. A delete of a version that is locked is 403 AccessDenied, as on S3.
//
// Unlike S3, a lock needs no bucket made for it: any version of a bucket with versions can be locked. With Fake.NoVersions only
// DeleteObject is left of these calls.

import (
	"encoding/xml"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// nullID is the version id of an object of a bucket without versions.
const nullID = "null"

// version is one version of a key in a bucket with versions: an object, or a delete marker.
type version struct {
	object
	id     string
	marker bool
	mode   string // of the retention: "", "GOVERNANCE" or "COMPLIANCE"
	until  time.Time
	hold   bool
}

// keep adds o as the newest version of key; the caller holds the lock. It does nothing in a bucket without versions.
func (f *Fake) keep(bucket, key string, o object, marker bool) {
	history, ok := f.history[bucket]
	if !ok {
		return
	}
	f.nextID++
	// "." and "+" in an id: a driver passes it through as it is.
	v := &version{object: o, id: "v." + strconv.Itoa(f.nextID) + "+x", marker: marker}
	if f.suspended[bucket] {
		// A suspended bucket has one "null" version of a key, which a write or a delete replaces.
		v.id = nullID
		history[key] = slices.DeleteFunc(history[key], func(v *version) bool { return v.id == nullID })
	}
	history[key] = append([]*version{v}, history[key]...)
}

// versionHeaders names v in the headers of an answer, as S3 does in a bucket with versions.
func versionHeaders(w http.ResponseWriter, v *version) {
	w.Header().Set("X-Amz-Version-Id", v.id)
	if v.marker {
		w.Header().Set("X-Amz-Delete-Marker", "true")
	}
}

// versionsOf is every version of key, newest first; the caller holds the lock. A bucket without versions has one, "null".
func (f *Fake) versionsOf(bucket, key string) []*version {
	if history, ok := f.history[bucket]; ok {
		return history[key]
	}
	if o, ok := f.buckets[bucket][key]; ok {
		return []*version{{object: o, id: nullID}}
	}
	return nil
}

// extra answers the calls of this file, and says whether it did.
func (f *Fake) extra(w http.ResponseWriter, r *http.Request, bucket, key string) bool {
	q := r.URL.Query()
	switch {
	case f.NoVersions && (q.Has("versioning") || q.Has("versions") || q.Has("retention") || q.Has("legal-hold")):
		fail(w, http.StatusNotImplemented, "NotImplemented")
	case r.Method == http.MethodPut && key == "" && q.Has("versioning"):
		f.setVersioning(w, r, bucket)
	case r.Method == http.MethodGet && key == "" && q.Has("versions"):
		f.listVersions(w, r, bucket)
	case (r.Method == http.MethodPut || r.Method == http.MethodGet) && key != "" && (q.Has("retention") || q.Has("legal-hold")):
		f.lock(w, r, bucket, key)
	case r.Method == http.MethodDelete && key != "":
		f.remove(w, r, bucket, key)
	default:
		return false
	}
	return true
}

// setVersioning enables the versions of a bucket, or suspends them.
func (f *Fake) setVersioning(w http.ResponseWriter, r *http.Request, bucket string) {
	var in struct {
		Status string `xml:"Status"`
	}
	if err := xml.NewDecoder(r.Body).Decode(&in); err != nil {
		fail(w, http.StatusBadRequest, "MalformedXML")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.suspended == nil {
		f.suspended = map[string]bool{}
	}
	f.suspended[bucket] = in.Status == "Suspended"
	if f.history == nil {
		f.history = map[string]map[string][]*version{}
	}
	if _, ok := f.history[bucket]; !ok {
		f.history[bucket] = map[string][]*version{}
		for key, o := range f.buckets[bucket] {
			f.history[bucket][key] = []*version{{object: o, id: nullID}}
		}
	}
	w.WriteHeader(http.StatusOK)
}

func (f *Fake) remove(w http.ResponseWriter, r *http.Request, bucket, key string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := r.URL.Query().Get("versionId")
	history, versioned := f.history[bucket]
	switch {
	case !versioned:
		if id == "" || id == nullID {
			delete(f.buckets[bucket], key)
		}
	case id == "":
		// A delete without a version only hides the object, also under a lock.
		f.keep(bucket, key, object{at: time.Now()}, true)
		delete(f.buckets[bucket], key)
		versionHeaders(w, history[key][0])
	default:
		i := slices.IndexFunc(history[key], func(v *version) bool { return v.id == id })
		if i < 0 {
			break
		}
		v := history[key][i]
		bypass := v.mode == "GOVERNANCE" && r.Header.Get("X-Amz-Bypass-Governance-Retention") == "true"
		if v.hold || (v.until.After(time.Now()) && !bypass) {
			fail(w, http.StatusForbidden, "AccessDenied")
			return
		}
		history[key] = slices.Delete(history[key], i, i+1)
		delete(f.buckets[bucket], key)
		if len(history[key]) == 0 {
			delete(history, key)
		} else if newest := history[key][0]; !newest.marker {
			f.buckets[bucket][key] = newest.object
		}
	}
	f.deleted(bucket, key)
	w.WriteHeader(http.StatusNoContent)
}

type retention struct {
	XMLName         xml.Name `xml:"Retention"`
	Mode            string   `xml:"Mode"`
	RetainUntilDate string   `xml:"RetainUntilDate"`
}

type legalHold struct {
	XMLName xml.Name `xml:"LegalHold"`
	Status  string   `xml:"Status"`
}

func (f *Fake) lock(w http.ResponseWriter, r *http.Request, bucket, key string) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		fail(w, http.StatusBadRequest, "IncompleteBody")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	q := r.URL.Query()
	versions := f.versionsOf(bucket, key)
	i := 0
	if id := q.Get("versionId"); id != "" {
		i = slices.IndexFunc(versions, func(v *version) bool { return v.id == id })
	}
	switch {
	case i < 0 || len(versions) == 0:
		fail(w, http.StatusNotFound, "NoSuchVersion")
		return
	case versions[i].marker:
		fail(w, http.StatusMethodNotAllowed, "MethodNotAllowed")
		return
	}
	v := versions[i]
	var out any
	switch {
	case r.Method == http.MethodPut && q.Has("retention"):
		var in retention
		if err := xml.Unmarshal(body, &in); err != nil {
			fail(w, http.StatusBadRequest, "MalformedXML")
			return
		}
		until, err := time.Parse(time.RFC3339, in.RetainUntilDate)
		if err != nil {
			fail(w, http.StatusBadRequest, "MalformedXML")
			return
		}
		v.mode, v.until = in.Mode, until
	case r.Method == http.MethodPut:
		var in legalHold
		if err := xml.Unmarshal(body, &in); err != nil {
			fail(w, http.StatusBadRequest, "MalformedXML")
			return
		}
		v.hold = in.Status == "ON"
	case q.Has("retention") && v.mode != "":
		out = retention{Mode: v.mode, RetainUntilDate: v.until.UTC().Format(time.RFC3339)}
	case q.Has("legal-hold") && v.hold:
		out = legalHold{Status: "ON"}
	default:
		fail(w, http.StatusNotFound, "NoSuchObjectLockConfiguration")
		return
	}
	if out == nil {
		w.WriteHeader(http.StatusOK)
		return
	}
	w.Header().Set("Content-Type", "application/xml")
	_ = xml.NewEncoder(w).Encode(out)
}

type versionEntry struct {
	Key       string `xml:"Key"`
	VersionID string `xml:"VersionId"`
	IsLatest  bool   `xml:"IsLatest"`
	Size      int    `xml:"Size,omitempty"`
}

type versionsResult struct {
	XMLName             xml.Name       `xml:"ListVersionsResult"`
	Name                string         `xml:"Name"`
	Prefix              string         `xml:"Prefix"`
	EncodingType        string         `xml:"EncodingType,omitempty"`
	MaxKeys             int            `xml:"MaxKeys"`
	IsTruncated         bool           `xml:"IsTruncated"`
	NextKeyMarker       string         `xml:"NextKeyMarker,omitempty"`
	NextVersionIDMarker string         `xml:"NextVersionIdMarker,omitempty"`
	Versions            []versionEntry `xml:"Version"`
	DeleteMarkers       []versionEntry `xml:"DeleteMarker"`
}

func (f *Fake) listVersions(w http.ResponseWriter, r *http.Request, bucket string) {
	q := r.URL.Query()
	prefix, keyMarker, idMarker := q.Get("prefix"), q.Get("key-marker"), q.Get("version-id-marker")
	maxKeys := 1000
	if n, err := strconv.Atoi(q.Get("max-keys")); err == nil && n > 0 {
		maxKeys = min(n, 1000)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var keys []string
	seen := map[string]bool{}
	for k := range f.buckets[bucket] {
		seen[k] = true
	}
	for k := range f.history[bucket] {
		seen[k] = true
	}
	for k := range seen {
		if strings.HasPrefix(k, prefix) && k >= keyMarker {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	encode := func(s string) string { return s }
	res := versionsResult{Name: bucket, EncodingType: q.Get("encoding-type"), MaxKeys: maxKeys}
	if res.EncodingType == "url" {
		encode = func(s string) string { return strings.ReplaceAll(url.QueryEscape(s), "%2F", "/") }
	}
	res.Prefix = encode(prefix)
	n, lastKey, lastID := 0, "", ""
	for _, k := range keys {
		versions := f.versionsOf(bucket, k)
		from := 0
		if k == keyMarker && keyMarker != "" {
			if idMarker == "" {
				continue
			}
			i := slices.IndexFunc(versions, func(v *version) bool { return v.id == idMarker })
			if i < 0 {
				fail(w, http.StatusBadRequest, "InvalidArgument")
				return
			}
			from = i + 1
		}
		for i := from; i < len(versions); i++ {
			if n == maxKeys {
				res.IsTruncated = true
				res.NextKeyMarker, res.NextVersionIDMarker = encode(lastKey), lastID
				w.Header().Set("Content-Type", "application/xml")
				_ = xml.NewEncoder(w).Encode(res)
				return
			}
			v := versions[i]
			e := versionEntry{Key: encode(k), VersionID: v.id, IsLatest: i == 0, Size: len(v.data)}
			if v.marker {
				res.DeleteMarkers = append(res.DeleteMarkers, e)
			} else {
				res.Versions = append(res.Versions, e)
			}
			n, lastKey, lastID = n+1, k, v.id
		}
	}
	w.Header().Set("Content-Type", "application/xml")
	_ = xml.NewEncoder(w).Encode(res)
}
