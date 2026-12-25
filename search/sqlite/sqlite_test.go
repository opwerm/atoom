package sqlite_test

import (
	"path/filepath"
	"testing"

	"atoom.id/search"
	"atoom.id/search/conformance"
	"atoom.id/search/sqlite"
	"atoom.id/search/words"
)

func kitSchema(t testing.TB) *search.Schema {
	t.Helper()
	s, err := search.ParseDeclaration(conformance.Declaration())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func openFile(t testing.TB, path string, s *search.Schema) (*sqlite.Driver, error) {
	t.Helper()
	w, err := words.New(words.Options{Languages: s.Languages()})
	if err != nil {
		t.Fatal(err)
	}
	return sqlite.Open(t.Context(), sqlite.Options{Path: path, Schema: s, Words: w})
}

func newDriver(t testing.TB) (*sqlite.Driver, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "search.db")
	d, err := openFile(t, path, kitSchema(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := d.Close(); err != nil {
			t.Error(err)
		}
	})
	return d, path
}

func TestConformance(t *testing.T) {
	d, _ := newDriver(t)
	wp, w := d.WriteHandler()
	rp, r := d.ReadHandler()
	c, stop := conformance.InProcess(wp, w, rp, r)
	defer stop()
	for _, r := range conformance.Run(t.Context(), c, conformance.Options{}) {
		t.Run(r.Name, func(t *testing.T) {
			t.Log(r.Note)
			if r.Err != nil || r.Skipped != "" {
				t.Error(r.Skipped, r.Err)
			}
		})
	}
}
