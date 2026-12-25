package sqlite_test

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"atoom.id/search"
	"atoom.id/search/engine"
	searchv1alpha1 "atoom.id/search/gen/atoom/search/v1alpha1"
	"atoom.id/search/sqlite"
)

func text(s string) *searchv1alpha1.Value {
	return &searchv1alpha1.Value{Kind: &searchv1alpha1.Value_Text{Text: s}}
}

func document(id, tenant, value, words string) *searchv1alpha1.Change {
	return &searchv1alpha1.Change{Kind: &searchv1alpha1.Change_Put{Put: &searchv1alpha1.Document{
		Id: id, Tenant: tenant, TimeMs: 1,
		Fields: map[string]*searchv1alpha1.FieldValue{
			"kind": {Values: []*searchv1alpha1.Value{text(value + "kind")}}, "label": {Values: []*searchv1alpha1.Value{text(value + "label")}},
			"membership": {Elements: []*searchv1alpha1.Element{{Members: map[string]*searchv1alpha1.Value{"folder": text(value + "folder")}}}},
		},
		Parts: []*searchv1alpha1.Part{{Name: value + "part", Text: words}},
	}}}
}

func apply(t testing.TB, d *sqlite.Driver, scope, state string, cs ...*searchv1alpha1.Change) {
	t.Helper()
	c, err := d.GetCursor(t.Context(), connect.NewRequest(&searchv1alpha1.GetCursorRequest{Scope: scope}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Apply(t.Context(), connect.NewRequest(&searchv1alpha1.ApplyRequest{Scope: scope, ExpectRevision: c.Msg.GetCursor().GetRevision(), NextState: []byte(state), Changes: cs})); err != nil {
		t.Fatal(err)
	}
}

// left names the files of a database that hold a text.
func left(t testing.TB, path, what string) (out []string) {
	t.Helper()
	for _, end := range []string{"", "-wal", "-shm", "-journal"} {
		b, err := os.ReadFile(path + end) //nolint:gosec // the test's own file
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(b, []byte(what)) {
			out = append(out, "file"+end)
		}
	}
	return out
}

// TestEraseLeavesNothing removes and replaces documents and reads the bytes of the files.
func TestEraseLeavesNothing(t *testing.T) {
	for _, analyzed := range []bool{false, true} {
		t.Run(fmt.Sprint("analyzed=", analyzed), func(t *testing.T) {
			d, path := newDriver(t)
			// One document in ten goes: too few for FTS5 to merge its segments of its own accord.
			var cs, gone []*searchv1alpha1.Change
			for i := range 1000 {
				if i%10 > 0 {
					cs = append(cs, document(fmt.Sprint("keptid", i), "kept", "kept", fmt.Sprintf("kept%d plain words ", i)))
					continue
				}
				id := fmt.Sprintf("a%03dsecretid", i)
				if i%20 == 0 {
					gone = append(gone, &searchv1alpha1.Change{Kind: &searchv1alpha1.Change_RemoveId{RemoveId: id}})
				} else {
					id = fmt.Sprint("keptid", i)
					gone = append(gone, document(id, "kept", "kept", "other words"))
				}
				name := fmt.Sprintf("a%03dsecret", i)
				cs = append(cs, document(id, name+"tenant", name, strings.Repeat(name+"word plain ", 20)))
			}
			apply(t, d, "s", "the secret state", cs...)
			apply(t, d, "s2", "", document("keptid", "kept", "kept", "plain words"))
			if analyzed { // by an administrator: the driver never does
				db, err := sql.Open("sqlite", path)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := db.ExecContext(t.Context(), "analyze"); err != nil {
					t.Fatal(err)
				}
				var samples int
				if err := db.QueryRowContext(t.Context(), "select count(*) from sqlite_stat4").Scan(&samples); err != nil {
					t.Fatal(err)
				}
				t.Log("samples of ANALYZE:", samples)
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
			}
			apply(t, d, "s", "the state", gone...)
			secrets := []string{"secretword", "secretid", "secrettenant", "secretkind", "secretlabel", "secretfolder", "secretpart", "secret state"}
			for _, s := range secrets {
				if left(t, path, s) == nil {
					t.Errorf("the test does not see %q even before Erase", s)
				}
			}
			if _, err := d.Erase(t.Context(), connect.NewRequest(&searchv1alpha1.EraseRequest{})); err != nil {
				t.Fatal(err)
			}
			for _, s := range append(secrets, "secret") {
				if f := left(t, path, s); f != nil {
					t.Errorf("%q is still in %v", s, f)
				}
			}
			r, err := d.Search(t.Context(), connect.NewRequest(&searchv1alpha1.SearchRequest{Query: &searchv1alpha1.Query{Scopes: []string{"s", "s2"}, Tenants: []string{"*"}, Text: "plain"}, PageSize: 200}))
			if err != nil || len(r.Msg.GetHits()) != 200 {
				t.Errorf("after Erase: %d hits, %v", len(r.Msg.GetHits()), err)
			}
		})
	}
}

func TestAnotherBuildIsRefusedAndARestartKeepsAll(t *testing.T) {
	path := t.TempDir() + "/search.db"
	d, err := openFile(t, path, kitSchema(t))
	if err != nil {
		t.Fatal(err)
	}
	apply(t, d, "s", "here", document("a", "t", "v", "alpha"))
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	if i, err := os.Stat(path); err != nil || i.Mode().Perm() != 0o600 {
		t.Errorf("the mode of the file is %v, %v", i.Mode(), err)
	}
	other, err := search.NewSchema(&searchv1alpha1.Declaration{Languages: []string{"en"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := openFile(t, path, other); !errors.Is(err, engine.ErrBuild) {
		t.Errorf("another declaration: %v", err)
	}
	if d, err = openFile(t, path, kitSchema(t)); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	c, err := d.GetCursor(t.Context(), connect.NewRequest(&searchv1alpha1.GetCursorRequest{Scope: "s"}))
	if err != nil || c.Msg.GetCursor().GetRevision() != 1 || string(c.Msg.GetCursor().GetState()) != "here" {
		t.Errorf("the cursor after a restart: %v, %v", c, err)
	}
	r, err := d.Search(t.Context(), connect.NewRequest(&searchv1alpha1.SearchRequest{Query: &searchv1alpha1.Query{Scopes: []string{"s"}, Tenants: []string{"t"}, Text: "alpha"}}))
	if err != nil || len(r.Msg.GetHits()) != 1 {
		t.Errorf("a search after a restart: %v, %v", r, err)
	}
}
