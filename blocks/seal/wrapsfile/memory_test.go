package wrapsfile_test

import (
	"bufio"
	"bytes"
	"crypto/ecdh"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"atoom.id/blocks/seal/internal/label"
	"atoom.id/blocks/seal/wrapsfile"
)

// heapSampler notes the most that is live on the heap at points of a read.
type heapSampler struct {
	io.ReadSeeker
	every, next, done int64
	most              uint64
}

func live() uint64 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

func (s *heapSampler) Read(p []byte) (int, error) {
	n, err := s.ReadSeeker.Read(p)
	s.done += int64(n)
	if s.done >= s.next {
		s.next += s.every
		s.most = max(s.most, live())
	}
	return n, err
}

// TestReadDoesNotHoldTheFile reads 200 000 made-up wraps, about 90 MB, and looks at what is live while it reads: a few MB at most, where
// holding the wraps would take more than the file.
func TestReadDoesNotHoldTheFile(t *testing.T) {
	const keys = 100_000
	path := filepath.Join(t.TempDir(), "large")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	sum := sha256.New()
	w := bufio.NewWriter(io.MultiWriter(file, sum))
	pair := []*ecdh.PublicKey{mainKey, recoveryKey}
	slices.SortFunc(pair, func(a, b *ecdh.PublicKey) int { return strings.Compare(label.Recipient(a), label.Recipient(b)) })
	first := wrapLine("SCOPE", "data", 1, pair[0], mainKey) + "\n"
	second := wrapLine("SCOPE", "data", 1, pair[1], mainKey) + "\n"
	_, _ = fmt.Fprintln(w, headerLine(2*keys, 0, mainKey, recoveryKey))
	for i := range keys {
		scope := fmt.Sprintf("s%07d", i)
		_, _ = w.WriteString(strings.Replace(first, "SCOPE", scope, 1))
		_, _ = w.WriteString(strings.Replace(second, "SCOPE", scope, 1))
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Fprintf(file, "{\"end\":\"%s\"}\n", hex.EncodeToString(sum.Sum(nil))); err != nil {
		t.Fatal(err)
	}
	size, err := file.Seek(0, io.SeekCurrent)
	if err != nil {
		t.Fatal(err)
	}
	first, second = "", ""
	before := live()
	r := &heapSampler{ReadSeeker: file, every: size / 20, next: size / 20}
	f, err := wrapsfile.Read(r, expectation())
	if err != nil {
		t.Fatal(err)
	}
	after := live()
	if f.Report.Wraps != 2*keys {
		t.Fatalf("took %d wraps", f.Report.Wraps)
	}
	const bound = 8 << 20
	most := max(r.most, after)
	t.Logf("file %d octets; live before %d, most during the read %d, after %d", size, before, r.most, after)
	if most > before+bound {
		t.Fatalf("the read holds %d octets more than before", most-before)
	}
}

// fuzzSeeds are files to start from.
func fuzzSeeds() [][]byte {
	whole := summed(example())
	return [][]byte{whole, summed(example()[:1]), whole[:len(whole)/2], bytes.ReplaceAll(whole, []byte(`"data"`), []byte(`"Data"`)), []byte("{}\n")}
}

// check holds what is true of every answer of Read.
func check(t *testing.T, file []byte) {
	x := expectation()
	x.Limits = wrapsfile.Limits{Wraps: 64, Marks: 64, Bytes: 1 << 20}
	f, err := read(file, x)
	if (f == nil) == (err == nil) {
		t.Fatalf("a file %v and an error %v", f, err)
	}
	if err != nil {
		var r *wrapsfile.Refusal
		if !asRefusal(err, &r) {
			t.Fatalf("an error that is no refusal: %v", err)
		}
		return
	}
	// A taken file has the sum of all that stands before its end line, and nothing after it.
	end := bytes.LastIndexByte(file[:len(file)-1], '\n') + 1
	sum := sha256.Sum256(file[:end])
	if file[len(file)-1] != '\n' || f.Report.Sum != hex.EncodeToString(sum[:]) {
		t.Fatalf("taken with another sum: %q", file)
	}
	if f.Report.Wraps > 64 || f.Report.Marks > 64 {
		t.Fatalf("beyond the limits: %+v", f.Report)
	}
}

// FuzzRead gives Read any octets.
func FuzzRead(f *testing.F) {
	for _, s := range fuzzSeeds() {
		f.Add(s)
	}
	f.Fuzz(check)
}

// FuzzReadSummed gives Read any lines with the end line that holds for them, so that the fuzzer reaches the rules behind the sum.
func FuzzReadSummed(f *testing.F) {
	for _, s := range fuzzSeeds() {
		if i := bytes.LastIndex(s, []byte(`{"end"`)); i >= 0 {
			f.Add(s[:i])
		}
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		sum := sha256.Sum256(body)
		check(t, append(slices.Clone(body), fmt.Sprintf("{\"end\":\"%s\"}\n", hex.EncodeToString(sum[:]))...))
	})
}
