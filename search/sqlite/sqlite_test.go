package sqlite_test

import (
	"crypto/sha512"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"atoom.id/search"
	"atoom.id/search/conformance"
	"atoom.id/search/engine"
	searchv1alpha1 "atoom.id/search/gen/atoom/search/v1alpha1"
	"atoom.id/search/gen/atoom/search/v1alpha1/searchv1alpha1connect"
	"atoom.id/search/sqlite"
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
	return sqlite.Open(t.Context(), sqlite.Options{Path: path, Schema: s})
}

func newDriver(t testing.TB) (*sqlite.Driver, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "search.db")
	return newDriverOf(t, path, kitSchema(t), ""), path
}

func newDriverOf(t testing.TB, path string, s *search.Schema, lists string) *sqlite.Driver {
	t.Helper()
	d, err := sqlite.Open(t.Context(), sqlite.Options{Path: path, Schema: s, WordLists: lists})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := d.Close(); err != nil {
			t.Error(err)
		}
	})
	return d
}

// The two long tests run beside each other: one after the other they come near the ten minutes under the race detector.
func TestConformance(t *testing.T) {
	t.Parallel()
	d, _ := newDriver(t)
	wp, w := d.WriteHandler()
	rp, r := d.ReadHandler()
	c, stop := conformance.InProcess(wp, w, rp, r)
	defer stop()
	// Fewer random queries than the kit's own number: SQLite in Go is some 25 times slower under the race detector, and with all of them the
	// tests of this package take longer than the ten minutes that go test gives them. conformance.sh runs them all.
	for _, r := range conformance.Run(t.Context(), c, conformance.Options{Queries: 150}) {
		t.Run(r.Name, func(t *testing.T) {
			t.Log(r.Note)
			if r.Err != nil || r.Skipped != "" {
				t.Error(r.Skipped, r.Err)
			}
		})
	}
}

// serve opens a driver under a declaration and connects to it.
func serve(t *testing.T, declaration []byte, lists string) conformance.Clients {
	t.Helper()
	s, err := search.ParseDeclaration(declaration)
	if err != nil {
		t.Fatal(err)
	}
	d := newDriverOf(t, filepath.Join(t.TempDir(), "search.db"), s, lists)
	wp, w := d.WriteHandler()
	rp, r := d.ReadHandler()
	c, stop := conformance.InProcess(wp, w, rp, r)
	t.Cleanup(stop)
	return c
}

func TestTheLimitsWithEveryLanguage(t *testing.T) {
	t.Parallel()
	if err := conformance.RunEveryLanguage(t.Context(), serve(t, conformance.EveryLanguage(), "")); err != nil {
		t.Error(err)
	}
}

// With word lists a form is found that no rule reaches, and only the declared lists are taken.
func TestWordLists(t *testing.T) {
	const lists = "../words/testdata/lists"
	b, err := os.ReadFile(lists + "/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	digest := fmt.Sprintf("%x", sha512.Sum384(b))
	c := serve(t, []byte(`{"languages": ["en", "nl", "ru"], "word_lists": "`+digest+`"}`), lists)
	put := func(id, text string) *searchv1alpha1.Change {
		return &searchv1alpha1.Change{Kind: &searchv1alpha1.Change_Put{Put: &searchv1alpha1.Document{Id: id, Tenant: "t", Parts: []*searchv1alpha1.Part{{Text: text}}}}}
	}
	if _, err := c.Write.Apply(t.Context(), connect.NewRequest(&searchv1alpha1.ApplyRequest{Scope: "s", Changes: []*searchv1alpha1.Change{
		put("nl", "Wij hebben het huisje gekocht"), put("ru", "Дети, он шёл домой")}})); err != nil {
		t.Fatal(err)
	}
	for q, want := range map[string]string{"kopen": "nl", "huis kocht": "nl", `"kopen"`: "", "идти": "ru", "ребёнок -кот": "ru", "ребёнок -идти": ""} {
		r, err := c.Read.Search(t.Context(), connect.NewRequest(&searchv1alpha1.SearchRequest{Query: &searchv1alpha1.Query{Text: q, Scopes: []string{"s"}, Tenants: []string{"t"}}}))
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		for _, h := range r.Msg.GetHits() {
			got += h.GetId()
		}
		if got != want {
			t.Errorf("%s finds %q, want %q", q, got, want)
		}
	}
	other, err := search.ParseDeclaration([]byte(`{"languages": ["en"], "word_lists": "` + strings.Repeat("0", 96) + `"}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{lists, ""} {
		if _, err := sqlite.Open(t.Context(), sqlite.Options{Path: filepath.Join(t.TempDir(), "x.db"), Schema: other, WordLists: dir}); !errors.Is(err, engine.ErrWords) {
			t.Errorf("other lists than the declared ones, in %q: %v", dir, err)
		}
	}
}

// The driver keeps no vectors, and says so.
func TestNoVectors(t *testing.T) {
	d, _ := newDriver(t)
	mux := http.NewServeMux()
	mux.Handle(d.WriteHandler())
	server := httptest.NewServer(mux)
	defer server.Close()
	client := searchv1alpha1connect.NewSearchWriteServiceClient(server.Client(), server.URL)
	got, err := client.Capabilities(t.Context(), connect.NewRequest(&searchv1alpha1.CapabilitiesRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	if got.Msg.GetVectors() {
		t.Error("Capabilities says that there are vectors")
	}
}
