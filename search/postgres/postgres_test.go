package postgres_test

import (
	"context"
	"crypto/rand"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"

	"atoom.id/search"
	"atoom.id/search/conformance"
	"atoom.id/search/engine"
	searchv1alpha1 "atoom.id/search/gen/atoom/search/v1alpha1"
	"atoom.id/search/postgres"
)

// dsn is the server of the tests: ATOOM_POSTGRES_DSN, a throwaway one whose role may do everything (conformance.sh starts one).
func dsn(t testing.TB) string {
	t.Helper()
	s := os.Getenv("ATOOM_POSTGRES_DSN")
	if s == "" {
		if os.Getenv("ATOOM_REQUIRE_POSTGRES") != "" {
			t.Fatal("ATOOM_POSTGRES_DSN names no server and the run is required to use one")
		}
		t.Skip("ATOOM_POSTGRES_DSN names no server")
	}
	return s
}

func kitSchema(t testing.TB) *search.Schema {
	t.Helper()
	s, err := search.ParseDeclaration(conformance.Declaration())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func openSchema(t testing.TB, name string, s *search.Schema) (*postgres.Driver, error) {
	t.Helper()
	return postgres.Open(t.Context(), postgres.Options{Settings: postgres.Settings{DSN: dsn(t)}, PGSchema: name, Schema: s})
}

// dial connects as the role of the tests.
func dial(t testing.TB) *pgx.Conn {
	t.Helper()
	c, err := pgx.Connect(t.Context(), dsn(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close(t.Context()) })
	return c
}

func newDriver(t testing.TB) (*postgres.Driver, string) {
	t.Helper()
	return newDriverOf(t, kitSchema(t), "")
}

func newDriverOf(t testing.TB, s *search.Schema, lists string) (*postgres.Driver, string) {
	t.Helper()
	var b [6]byte
	_, _ = rand.Read(b[:])
	name := "test_" + hex.EncodeToString(b[:])
	d, err := postgres.Open(t.Context(), postgres.Options{Settings: postgres.Settings{DSN: dsn(t)}, PGSchema: name, Schema: s, WordLists: lists})
	if err != nil {
		t.Fatal(err)
	}
	c, err := pgx.Connect(t.Context(), dsn(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		d.Close()
		ctx := context.Background()
		if _, err := c.Exec(ctx, "drop schema "+name+" cascade"); err != nil {
			t.Error(err)
		}
		_ = c.Close(ctx)
	})
	return d, name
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

// serve opens a driver under a declaration and connects to it.
func serve(t *testing.T, declaration []byte, lists string) conformance.Clients {
	t.Helper()
	s, err := search.ParseDeclaration(declaration)
	if err != nil {
		t.Fatal(err)
	}
	d, _ := newDriverOf(t, s, lists)
	wp, w := d.WriteHandler()
	rp, r := d.ReadHandler()
	c, stop := conformance.InProcess(wp, w, rp, r)
	t.Cleanup(stop)
	return c
}

func TestTheLimitsWithEveryLanguage(t *testing.T) {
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
		if _, err := postgres.Open(t.Context(), postgres.Options{Settings: postgres.Settings{DSN: dsn(t)}, Schema: other, WordLists: dir}); !errors.Is(err, engine.ErrWords) {
			t.Errorf("other lists than the declared ones, in %q: %v", dir, err)
		}
	}
}
