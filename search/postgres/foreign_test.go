package postgres_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"testing"

	searchv1alpha1 "atoom.id/search/gen/atoom/search/v1alpha1"
)

// TestATableOfOthersIsLeftAlone opens and erases in a schema that holds a table which is not of the search.
func TestATableOfOthersIsLeftAlone(t *testing.T) {
	var b [6]byte
	_, _ = rand.Read(b[:])
	name := "test_" + hex.EncodeToString(b[:])
	c := dial(t)
	for _, q := range []string{`create schema ` + name, `create table ` + name + `.others(word text)`, `insert into ` + name + `.others values ('theirs')`} {
		if _, err := c.Exec(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	// What a rewrite changes is the file of a table, and what the statistics of a column are set to.
	state := func() (file uint32, statistics int) {
		t.Helper()
		if err := c.QueryRow(t.Context(), `select r.relfilenode, coalesce(a.attstattarget::int, -1) from pg_class r join pg_attribute a on a.attrelid = r.oid and a.attname = 'word'
			where r.oid = $1::regclass`, name+".others").Scan(&file, &statistics); err != nil {
			t.Fatal(err)
		}
		return file, statistics
	}
	file, statistics := state()
	d, err := openSchema(t, name, kitSchema(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		d.Close()
		if _, err := c.Exec(context.Background(), "drop schema "+name+" cascade"); err != nil {
			t.Error(err)
		}
	})
	apply(t, d, "s", "", document("a", "t", "v", "alpha"), &searchv1alpha1.Change{Kind: &searchv1alpha1.Change_RemoveId{RemoveId: "a"}})
	if err := erase(t, d); err != nil {
		t.Fatal(err)
	}
	if f, s := state(); f != file || s != statistics {
		t.Errorf("the table of others was changed: file %d, then %d; statistics %d, then %d", file, f, statistics, s)
	}
}
