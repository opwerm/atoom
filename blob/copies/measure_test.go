package copies_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"atoom.id/blob/copies"
)

// A measurement by hand, not part of the tests: ATOOM_COPIES_MEASURE names an empty directory, and 100,000 small files are written
// there, then listed and compared as after a lost state (record 0089, "To be tried"): once read from the directory, and once over
// the file port from a server in memory on the loopback.
//
//	ATOOM_COPIES_MEASURE=/path/to/an/empty/directory go test -run TestMeasure -v -timeout 30m .
func TestMeasureALostState(t *testing.T) {
	dir := os.Getenv("ATOOM_COPIES_MEASURE")
	if dir == "" {
		t.Skip("a measurement by hand: ATOOM_COPIES_MEASURE is not set")
	}
	const files = 100_000
	l := copies.Line{Name: "log"}
	srv := &server{files: map[string]string{}, page: 10_000}
	for i := range files {
		name := fmt.Sprintf("log/%03d/%06d", i/1000, i)
		data := fmt.Sprintf("%0200d", i)
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil { //nolint:gosec // the directory the person who runs it names
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil { //nolint:gosec // as above
			t.Fatal(err)
		}
		srv.files[name] = data
		l.Files = append(l.Files, copies.File{Name: name, Size: int64(len(data)), SHA256: sha256.Sum256([]byte(data))})
	}
	for what, store := range map[string]copies.Store{"the directory": copies.Dir(dir), "the file port": copies.Port(srv.client(t))} {
		state, err := copies.NewFileState(filepath.Join(t.TempDir(), "state.json"))
		if err != nil {
			t.Fatal(err)
		}
		c, err := copies.New(copies.Options{
			Source: copies.Dir(dir), State: state, Alert: func(a copies.Alert) { t.Errorf("%v", a) },
			Targets: []copies.Target{{Name: "out", Word: copies.Outside, Store: store}},
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, pass := range []string{"the state is lost: list and compare", "a finished line"} {
			begin := time.Now()
			if err := c.Copy(context.Background(), []copies.Line{l}); err != nil {
				t.Fatal(err)
			}
			t.Logf("%s, %s: %s", what, pass, time.Since(begin).Round(time.Millisecond))
		}
		r, err := c.Report(context.Background(), []copies.Line{l})
		if err != nil || len(r.Files) != files || !r.Files[files-1].Has {
			t.Fatalf("%s: %v, %d", what, err, len(r.Files))
		}
	}
}
