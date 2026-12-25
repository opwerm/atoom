package postgres_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"

	"atoom.id/search"
	"atoom.id/search/engine"
	searchv1alpha1 "atoom.id/search/gen/atoom/search/v1alpha1"
	"atoom.id/search/postgres"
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

func apply(t testing.TB, d *postgres.Driver, scope, state string, cs ...*searchv1alpha1.Change) {
	t.Helper()
	c, err := d.GetCursor(t.Context(), connect.NewRequest(&searchv1alpha1.GetCursorRequest{Scope: scope}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Apply(t.Context(), connect.NewRequest(&searchv1alpha1.ApplyRequest{Scope: scope, ExpectRevision: c.Msg.GetCursor().GetRevision(), NextState: []byte(state), Changes: cs})); err != nil {
		t.Fatal(err)
	}
}

func erase(t testing.TB, d *postgres.Driver) error {
	t.Helper()
	_, err := d.Erase(t.Context(), connect.NewRequest(&searchv1alpha1.EraseRequest{}))
	return err
}

func count(t testing.TB, d *postgres.Driver, words string) int {
	t.Helper()
	r, err := d.Search(t.Context(), connect.NewRequest(&searchv1alpha1.SearchRequest{Query: &searchv1alpha1.Query{Scopes: []string{"s"}, Tenants: []string{"*"}, Text: words}, PageSize: 200}))
	if err != nil {
		t.Fatal(err)
	}
	return len(r.Msg.GetHits())
}

// left names the files of the database, its catalogues included, that hold a text.
func left(t testing.TB, c *pgx.Conn, what string) []string {
	t.Helper()
	if _, err := c.Exec(t.Context(), `checkpoint`); err != nil {
		t.Fatal(err)
	}
	rows, err := c.Query(t.Context(), `select coalesce((select relname from pg_class where relfilenode::text = split_part(split_part(f, '.', 1), '_', 1)), 'file ' || f)
		from (select oid from pg_database where datname = current_database()) d cross join lateral pg_ls_dir('base/' || d.oid) f
		where position(convert_to($1, 'UTF8') in pg_read_binary_file('base/' || d.oid || '/' || f, 0, 1000000000, true)) > 0 order by 1`, what)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestEraseLeavesNothing removes and replaces documents and reads the files of the server. The write-ahead log is not among them
// (docs/erase.md).
func TestEraseLeavesNothing(t *testing.T) {
	d, name := newDriver(t)
	c := dial(t)
	secret := strings.TrimPrefix(name, "test_") + "x"
	exec := func(q string) {
		t.Helper()
		if _, err := c.Exec(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	// A long text goes to a table of its own, compressed, where this test would not see it: it is kept as it is here.
	exec(`alter table ` + name + `.part alter column words set storage external`)
	var cs, gone []*searchv1alpha1.Change
	for i := range 1000 {
		if i%10 > 0 {
			cs = append(cs, document(fmt.Sprint("keptid", i), "kept", "kept", fmt.Sprintf("kept%d plain words ", i)))
			continue
		}
		mine := fmt.Sprintf("a%03d%s", i, secret)
		id := mine + "id"
		if i%20 == 0 {
			gone = append(gone, &searchv1alpha1.Change{Kind: &searchv1alpha1.Change_RemoveId{RemoveId: id}})
		} else {
			id = fmt.Sprint("keptid", i)
			gone = append(gone, document(id, "kept", "kept", "other words"))
		}
		var long strings.Builder
		for j := range i { // the last of them are far over a page
			fmt.Fprintf(&long, "%sword%d ", mine, j)
		}
		cs = append(cs, document(id, mine+"tenant", mine, mine+"word plain "+long.String()))
	}
	apply(t, d, "s", secret+"state", cs...)
	exec(`analyze`) // as the server does by itself
	apply(t, d, "s", "", gone...)
	secrets := []string{secret + "word", secret + "id", secret + "tenant", secret + "kind", secret + "label", secret + "folder", secret + "part", secret + "state"}
	for _, s := range secrets {
		f := left(t, c, s)
		if len(f) == 0 {
			t.Errorf("the test does not see %q even before Erase", s)
		}
		t.Log(s, f)
	}
	exec(`vacuum`)
	t.Log("after VACUUM:", left(t, c, secret))
	if err := erase(t, d); err != nil {
		t.Fatal(err)
	}
	exec(`analyze`)
	for _, s := range append(secrets, secret) {
		if f := left(t, c, s); len(f) > 0 {
			t.Errorf("%q is still in %v", s, f)
		}
	}
	if n := count(t, d, "plain"); n != 200 {
		t.Errorf("after Erase: %d hits", n)
	}
}

// TestEraseBesideAnOlderTransaction holds a transaction that still sees the removed rows: they go, or Erase waits until they can.
func TestEraseBesideAnOlderTransaction(t *testing.T) {
	d, name := newDriver(t)
	secret := strings.TrimPrefix(name, "test_") + "y"
	apply(t, d, "s", "", document("a", "t", "v", secret), document("b", "t", "v", "plain"))
	old, c := dial(t), dial(t)
	tx, err := old.BeginTx(t.Context(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(t.Context(), `select 1`); err != nil {
		t.Fatal(err)
	}
	apply(t, d, "s", "", &searchv1alpha1.Change{Kind: &searchv1alpha1.Change_RemoveId{RemoveId: "a"}})
	done := make(chan error, 1)
	go func() { done <- erase(t, d) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
		t.Log("Erase did not wait for the older transaction")
	case <-time.After(3 * time.Second):
		t.Log("Erase waits for the older transaction")
		if err := tx.Rollback(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if f := left(t, c, secret); len(f) > 0 {
		t.Errorf("still in %v", f)
	}
	_ = tx.Rollback(t.Context())
	if n := count(t, d, "plain"); n != 1 {
		t.Errorf("after Erase: %d hits", n)
	}
}

func TestAnotherBuildIsRefusedAndASchemaIsASearchOfItsOwn(t *testing.T) {
	d, name := newDriver(t)
	apply(t, d, "s", "here", document("a", "t", "v", "alpha"))
	other, err := search.NewSchema(&searchv1alpha1.Declaration{Languages: []string{"en"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := openSchema(t, name, other); !errors.Is(err, engine.ErrBuild) {
		t.Errorf("another declaration: %v", err)
	}
	again, err := openSchema(t, name, kitSchema(t))
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if n := count(t, again, "alpha"); n != 1 {
		t.Errorf("a second driver on the schema: %d hits", n)
	}
	beside, _ := newDriver(t)
	if n := count(t, beside, "alpha"); n != 0 {
		t.Errorf("another schema: %d hits", n)
	}
	for _, bad := range []string{"Bad", "pg_x", "9x", `x"; drop schema public; --`, "a.b"} {
		if _, err := openSchema(t, bad, kitSchema(t)); err == nil {
			t.Errorf("the schema name %q is accepted", bad)
		}
	}
}
