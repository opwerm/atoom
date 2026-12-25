package sqlite_test

import (
	"database/sql"
	"path/filepath"
	"testing"

	"atoom.id/search"
)

// hardNames is a declaration of legal names that joined would be equal (the values of x_v and an index of x; a group f_m_x and an index of
// the group f), or too long for a database that cuts names. It declares 5 text values of many and text members of groups.
const hardNames = `{"languages": ["en"], "fields": [
	{"name": "x", "type": "FIELD_TYPE_TEXT", "many": true},
	{"name": "x_v", "type": "FIELD_TYPE_TEXT", "many": true},
	{"name": "f", "type": "FIELD_TYPE_GROUP", "members": [{"name": "x", "type": "FIELD_TYPE_TEXT"}]},
	{"name": "f_m_x", "type": "FIELD_TYPE_GROUP", "members": [{"name": "x", "type": "FIELD_TYPE_TEXT"}]},
	{"name": "abcdefghijklmnopqrstuvwxyz_grp_1", "type": "FIELD_TYPE_GROUP", "members": [
		{"name": "abcdefghijklmnopqrstuvwxyz_mem_1", "type": "FIELD_TYPE_TEXT"},
		{"name": "abcdefghijklmnopqrstuvwxyz_mem_2", "type": "FIELD_TYPE_TEXT"}]}]}`

// hardIndexes is one index for each of the two fields of many values and the four text members, and two of doc.
const hardIndexes = 8

func TestNoDeclarationMakesTwoTablesOfOneName(t *testing.T) {
	s, err := search.ParseDeclaration([]byte(hardNames))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "search.db")
	newDriverOf(t, path, s, "")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var n int
	// An index of a primary key or of a unique constraint has no SQL.
	if err := db.QueryRowContext(t.Context(), `select count(*) from sqlite_schema where type = 'index' and sql is not null`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != hardIndexes {
		t.Errorf("%d indexes, not %d", n, hardIndexes)
	}
}
