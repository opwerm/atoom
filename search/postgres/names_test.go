package postgres_test

import (
	"testing"

	"atoom.id/search"
)

// hardNames is a declaration of legal names that joined would be equal (the values of x_v and an index of x; a group f_m_x and an index of
// the group f), or longer than the 63 bytes at which PostgreSQL cuts a name.
const hardNames = `{"languages": ["en"], "fields": [
	{"name": "x", "type": "FIELD_TYPE_TEXT", "many": true},
	{"name": "x_v", "type": "FIELD_TYPE_TEXT", "many": true},
	{"name": "f", "type": "FIELD_TYPE_GROUP", "members": [{"name": "x", "type": "FIELD_TYPE_TEXT"}]},
	{"name": "f_m_x", "type": "FIELD_TYPE_GROUP", "members": [{"name": "x", "type": "FIELD_TYPE_TEXT"}]},
	{"name": "abcdefghijklmnopqrstuvwxyz_grp_1", "type": "FIELD_TYPE_GROUP", "members": [
		{"name": "abcdefghijklmnopqrstuvwxyz_mem_1", "type": "FIELD_TYPE_TEXT"},
		{"name": "abcdefghijklmnopqrstuvwxyz_mem_2", "type": "FIELD_TYPE_TEXT"}]}]}`

// hardIndexes is one index for each of the two fields of many values and the four text members, two of doc and the one of the words.
const hardIndexes = 9

func TestNoDeclarationMakesTwoTablesOfOneName(t *testing.T) {
	s, err := search.ParseDeclaration([]byte(hardNames))
	if err != nil {
		t.Fatal(err)
	}
	_, name := newDriverOf(t, s, "")
	var n int
	if err := dial(t).QueryRow(t.Context(), `select count(*) from pg_index i join pg_class c on c.oid = i.indexrelid join pg_namespace s on s.oid = c.relnamespace
		where s.nspname = $1 and not i.indisprimary and not i.indisunique`, name).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != hardIndexes {
		t.Errorf("%d indexes, not %d", n, hardIndexes)
	}
}
