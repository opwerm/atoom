package engine

import (
	"fmt"
	"strconv"
	"strings"

	"atoom.id/search"
	searchv1alpha1 "atoom.id/search/gen/atoom/search/v1alpha1"
)

// Dialect is what differs between the databases: the tables, how the words of a place are kept, and how they are asked for.
type Dialect struct {
	name    string
	version string // of the tables; another one is another build
	syntax  syntax
	// params is the most parameters the database takes in one statement.
	params int
	// setup runs before the tables are made, and tables makes those of the places.
	setup  []string
	tables []string
	// put writes the ord-th place of the document that the two last values find, by its scope and its id. last runs after everything else.
	put func(ord int64, p place) (now, last []Statement)
	// drop removes the places of the documents that the condition finds.
	drop []string
	// table is the word index, its row named c; doc and first are the document and the place of that row, and match its condition with one ?.
	doc, first, table, match string
	// holds says that the row c itself matches one ?: a condition beside match, which it does not widen.
	holds string
	// A phrase of one ? stands near the row c when it stands in a place that is beside it, or in itself: one of the names of its document,
	// or one of the same text. stands selects, one column k, the documents and texts where the phrase stands, once for the statement:
	// the number of the document times 131,072, plus 0 for the names and 1 plus the number of the text otherwise. near is then the
	// condition on c, with joins added to its table. In near and joins, {p} is the name of the list that stands fills.
	stands, joins, near string
	// candidates, when not empty, selects the rows that answer one ?, the question of the query, with all that the conditions read of a
	// row. It is then run once, into the list found: stands reads that list, so that it looks only at the documents of the candidates,
	// and the rows of found are those that the conditions are put to.
	candidates string
	// documents reads the document d of each row of the list m, by its number and in no other way: a planner that knows nothing of the words
	// may think that reading every document is cheaper.
	documents string
	// A long set is asked with the values that a document has, which are few, and not with each value of the set. For that a planner needs
	// help, in one of two ways: byDocument stands before the column, or own is the rows of the table {t} for the document d.
	byDocument, own string
	// hidden is the condition that a document is not in the list h.
	hidden string
	// place joins the first place of the document to the row r.
	place string
	// ranked reads, for ORDER_BEST_MATCH, every place c of each document k: by the number of the document. words is the number of
	// words of the place c as written, one more for each gap between two names. held is holds for such a place.
	ranked, words, held string
	// The types: the number of a document, a whole number, a text that is compared byte by byte, and bytes.
	key, integer, text, bytes string
	// after ends the tables, those of Tables. It may be nil.
	after func(tables []string) []string
	// strict ends a table that has a primary key of its own.
	strict, strictKey string
}

// at finds a document by its scope and its id.
const at = `d.scope = ? and d.id = ?`

// SQLite is SQLite with FTS5, for a driver that reaches it in any way: a file, or a cluster over HTTP. A place is a row of part and a row of
// a contentless FTS5 table, both under the number of the document times 65,536 plus the order of the place.
func SQLite() *Dialect {
	return &Dialect{
		name:    "sqlite",
		version: "3",
		syntax:  syntax{and: " AND ", or: " OR ", next: " + ", begun: " *", quote: '"'},
		params:  32766, // SQLITE_MAX_VARIABLE_NUMBER
		tables: []string{
			`create table if not exists part(n integer primary key, name text not null, pos integer not null, txt integer not null) strict`,
			`create virtual table if not exists words using fts5(written, forms, beside, content='', contentless_delete=1, tokenize='ascii')`,
		},
		put: func(ord int64, p place) (now, last []Statement) {
			var written, forms, near strings.Builder
			size := 0
			for _, list := range [][]string{p.beside.written, p.beside.forms} {
				for _, k := range list {
					size += len(k) + len("\uE0FD? ")
				}
			}
			near.Grow(size)
			for _, w := range p.beside.written {
				besideKey(&near, w)
				near.WriteByte(' ')
			}
			for _, f := range p.beside.forms {
				besideFormKey(&near, f)
				near.WriteByte(' ')
			}
			seen := map[string]bool{}
			breaks := p.breaks
			for i, w := range p.words {
				if i > 0 {
					written.WriteByte(' ')
				}
				if len(breaks) > 0 && breaks[0] == i {
					written.WriteRune(brk)
					written.WriteByte(' ')
					breaks = breaks[1:]
				}
				key(&written, w.Exact)
				for _, f := range w.Forms {
					if !seen[f] {
						seen[f] = true
						formKey(&forms, f)
						forms.WriteByte(' ')
					}
				}
			}
			// FTS5 writes what it holds in memory to the file at every statement that may be taken back in part, such as an insert from a
			// select. So its rows are written together at the end, each by a statement of one row: a load takes half the time.
			return []Statement{{SQL: `insert into part(name, pos, txt, n) select ?, ?, ?, d.n * 65536 + ? from doc d where ` + at, Args: []any{p.name, p.position, int64(p.text), ord}}},
				[]Statement{{SQL: `insert into words(written, forms, beside, rowid) values (?, ?, ?, ? + (select d.n * 65536 from doc d where ` + at + `))`,
					Args: []any{written.String(), forms.String(), near.String(), ord}}}
		},
		drop: []string{
			`delete from words where rowid in (select p.n from doc d cross join part p where p.n >= d.n * 65536 and p.n < (d.n + 1) * 65536 and `,
			`delete from part where n in (select p.n from doc d cross join part p where p.n >= d.n * 65536 and p.n < (d.n + 1) * 65536 and `,
		},
		doc: `c.rowid / 65536`, first: `c.rowid`, table: `words c`, match: `c.words match ?`,
		// The rows of a phrase are listed once for the statement, and then each candidate is looked for among them. To ask FTS5 for one row
		// at a time begins the phrase anew at each, and took seconds for common words.
		holds: `c.rowid in (select rowid from words where words match ?)`,
		// Each candidate is looked up in the list by two numbers, whatever the number of places of its document: SQLite builds an index of
		// the list once.
		stands:    `select n / 65536 * 131072 + txt + 1 from part where n in (select rowid from words where words match ?)`,
		near:      `c.rowid / 65536 * 131072 in (select k from {p}) or c.rowid / 65536 * 131072 + 1 + (select txt from part where n = c.rowid) in (select k from {p})`,
		documents: `m cross join doc d where d.n = m.doc and `,
		hidden:    `d.n not in (select doc from h)`,
		// SQLite takes the key (doc, v) with every value of the set for each document otherwise.
		byDocument: `+`,
		place:      `p.n = r.first`,
		ranked:     `k cross join part c on c.n >= k.n * 65536 and c.n < (k.n + 1) * 65536`,
		// + keeps SQLite from looking for each row of the list among the places of each document: it reads the document's places.
		held: `+c.rowid in (select rowid from words where words match ?)`,
		// FTS5 keeps beside each row how many words each column has, as its own kind of number: the first is that of the words as
		// written, and at most 16,383 by the cut, so it takes one byte, or two of which the first has the highest bit.
		words: `(select case when b < 128 then b else (b - 128) * 128 + n end from (select
			instr('123456789ABCDEF', substr(h, 1, 1)) * 16 + instr('123456789ABCDEF', substr(h, 2, 1)) as b,
			instr('123456789ABCDEF', substr(h, 3, 1)) * 16 + instr('123456789ABCDEF', substr(h, 4, 1)) as n
			from (select hex(sz) as h from words_docsize where id = c.n)))`,
		key: `integer primary key`, integer: `integer`, text: `text`, bytes: `blob`, strict: ` strict`, strictKey: ` strict, without rowid`,
	}
}

// Postgres is PostgreSQL with a tsvector for each place. The words as written have their position and the label A; the base forms have one
// position after the last word and the label D, so that they are never a part of a phrase; the words beside the place have no position,
// and keys of their own.
func Postgres() *Dialect {
	return &Dialect{
		name:    "postgres",
		version: "3",
		syntax:  syntax{and: " & ", or: " | ", next: " <-> ", begun: ":*", quote: '\''},
		params:  65535, // the protocol counts them in 16 bits
		// Two drivers that start at once make the tables one after the other.
		setup: []string{`select pg_advisory_xact_lock(7092873391026)`},
		tables: []string{
			`create table if not exists part(doc bigint not null, ord bigint not null, name text not null, pos bigint not null, txt bigint not null, words tsvector not null, primary key (doc, ord))`,
			`create index if not exists part_words on part using gin (words)`,
		},
		put: func(ord int64, p place) (now, last []Statement) {
			return []Statement{{SQL: `insert into part(doc, ord, name, pos, txt, words) select d.n, cast(? as bigint), cast(? as text), cast(? as bigint), cast(? as bigint), cast(cast(? as text) as tsvector) from doc d where ` + at,
				Args: []any{ord, p.name, p.position, int64(p.text), vector(p)}}}, nil
		},
		drop: []string{`delete from part where doc in (select d.n from doc d where `},
		doc:  `c.doc`, first: `c.ord`, table: `part c`, match: `c.words @@ cast(cast(? as text) as tsquery)`,
		holds: `c.words @@ cast(cast(? as text) as tsquery)`,
		// The list is joined, not asked for each candidate: a join keeps one cost whatever the planner guesses of the size of the list.
		// The places of each document that answers the query are read once, by its number (offset 0: never by the word index, which would
		// look for the phrase again for each document), and those where the phrase stands are listed. All places of the phrase would be
		// many times as many for common words.
		candidates: `select doc, ord, txt, words from part where words @@ cast(cast(? as text) as tsquery)`,
		stands: `select distinct d.doc * 131072 + x.txt + 1 from (select distinct doc from found) d
			cross join lateral (select q.txt, q.words from part q where q.doc = d.doc offset 0) x where x.words @@ cast(cast(? as text) as tsquery)`,
		joins:     ` left join {p} {p}_names on {p}_names.k = c.doc * 131072 left join {p} {p}_text on {p}_text.k = c.doc * 131072 + c.txt + 1`,
		near:      `{p}_names.k is not null or {p}_text.k is not null`,
		documents: `m cross join lateral (select * from doc x where x.n = m.doc offset 0) d where `,
		hidden:    `not exists (select 1 from h where h.doc = d.n)`,
		// Both indexes of the table look for each value of the set otherwise, for every document (offset 0: the two selects stay two).
		own:   `(select * from {t} w where w.doc = d.n offset 0)`,
		place: `p.doc = r.n and p.ord = r.first`,
		// offset 0: by the number of the document, never by the word index.
		ranked: `k cross join lateral (select * from part x where x.doc = k.n offset 0) c`,
		held:   `c.words @@ cast(cast(? as text) as tsquery)`,
		// The last position of a word as written is the number of words and gaps. The positions of a word are in their order.
		words: `(select max(u.positions[cardinality(u.positions)]) from unnest(ts_filter(c.words, '{a}')) u)`,
		// PostgreSQL's statistics of a column are samples of what it holds, in a catalogue that no Erase of these tables reaches: only the
		// numbers of the documents and the places have them.
		// The schema may hold tables of others: only those of the search are changed. Their names are words and numbers of ours.
		after: func(tables []string) []string {
			return []string{`do $$ declare c record; begin
	for c in select a.attrelid::regclass as t, a.attname as n from pg_attribute a join pg_class r on r.oid = a.attrelid
		where r.relnamespace = current_schema()::regnamespace and r.relkind = 'r' and r.relname in ('` + strings.Join(tables, `', '`) + `')
			and a.attnum > 0 and a.attname not in ('n', 'doc', 'ord') loop
		execute format('alter table %s alter column %I set statistics 0', c.t, c.n);
	end loop;
end $$`}
		},
		key: `bigint generated always as identity primary key`, integer: `bigint`, text: `text collate "C"`, bytes: `bytea`,
	}
}

// formsAt is the position of every base form: after that of the last word, and of the gaps between names.
const formsAt = 16000

// vector writes a place as the text of a tsvector.
func vector(p place) string {
	var order []string
	positions := map[string][]byte{}
	forms := map[string]bool{}
	all, breaks, gaps := p.words, p.breaks, 0
	for i, w := range all {
		k := w.Exact
		if positions[k] == nil {
			order = append(order, k)
		} else {
			positions[k] = append(positions[k], ',')
		}
		if len(breaks) > 0 && breaks[0] == i { // one position is left out, so that no phrase runs from one name into the next
			gaps, breaks = gaps+1, breaks[1:]
		}
		positions[k] = append(strconv.AppendInt(positions[k], int64(i+1+gaps), 10), 'A')
	}
	var b strings.Builder
	for _, k := range order {
		b.WriteByte('\'')
		key(&b, k)
		b.WriteString("':")
		b.Write(positions[k])
		b.WriteByte(' ')
	}
	for _, w := range all {
		for _, f := range w.Forms {
			if !forms[f] {
				forms[f] = true
				b.WriteByte('\'')
				formKey(&b, f)
				b.WriteString("':" + strconv.Itoa(formsAt) + "D ")
			}
		}
	}
	for _, w := range p.beside.written {
		b.WriteByte('\'')
		besideKey(&b, w)
		b.WriteString("' ")
	}
	for _, f := range p.beside.forms {
		b.WriteByte('\'')
		besideFormKey(&b, f)
		b.WriteString("' ")
	}
	return b.String()
}

// The columns of a declared field. A name of the declaration is [a-z][a-z0-9_]{0,31}, and gets a prefix here, so it is never a word of SQL.
func column(f *searchv1alpha1.FieldDeclaration) string { return "f_" + f.GetName() }
func member(name string) string                        { return "m_" + name }

// The tables and indexes of a declaration have no name of it, only numbers: names that are joined can be the same for two legal
// declarations (the values of x_v and the index of x), and PostgreSQL cuts a name at 63 bytes, so that the second of two long ones would
// silently not be made. The number is that of the name among the sorted names, so it does not change with the order of a declaration, which
// the digest of the build does not know either.
func many(s *search.Schema, f *searchv1alpha1.FieldDeclaration) string {
	return "v" + rank(s.Fields(), f.GetName())
}

func group(s *search.Schema, f *searchv1alpha1.FieldDeclaration) string {
	return "g" + rank(s.Fields(), f.GetName())
}

func rank(all []*searchv1alpha1.FieldDeclaration, name string) string {
	n := 0
	for _, f := range all {
		if f.GetName() < name {
			n++
		}
	}
	return strconv.Itoa(n)
}

// Tables are the tables that hold the data of a declaration, the one of the build first. A driver that works on tables works on these only.
// The word index of SQLite is not among them.
func (*Dialect) Tables(s *search.Schema) []string {
	out := []string{"build", "cursor", "doc", "part"}
	for _, f := range s.Fields() {
		switch _, several, grouped := kind(f); {
		case several:
			out = append(out, many(s, f))
		case grouped:
			out = append(out, group(s, f))
		}
	}
	return out
}

func (x *Dialect) typeOf(f *searchv1alpha1.FieldDeclaration) string {
	if f.GetType() == searchv1alpha1.FieldType_FIELD_TYPE_TEXT {
		return x.text
	}
	return x.integer
}

func kind(f *searchv1alpha1.FieldDeclaration) (single, several, grouped bool) {
	switch {
	case f.GetType() == searchv1alpha1.FieldType_FIELD_TYPE_GROUP:
		return false, false, true
	case f.GetMany():
		return false, true, false
	}
	return true, false, false
}

// schema is the SQL that makes the tables of a declaration.
func (x *Dialect) schema(s *search.Schema) (out []string) {
	var columns strings.Builder
	var tables []string
	for _, f := range s.Fields() {
		single, several, _ := kind(f)
		switch {
		case single:
			fmt.Fprintf(&columns, ", %s %s", column(f), x.typeOf(f))
		case several:
			t := many(s, f)
			tables = append(tables,
				fmt.Sprintf(`create table if not exists %s(doc %s not null, v %s not null, primary key (doc, v))%s`, t, x.integer, x.typeOf(f), x.strictKey),
				fmt.Sprintf(`create index if not exists %s_v on %s(v, doc)`, t, t))
		default:
			t := group(s, f)
			var members strings.Builder
			for _, m := range f.GetMembers() {
				fmt.Fprintf(&members, ", %s %s", member(m.GetName()), x.typeOf(m))
				if m.GetType() == searchv1alpha1.FieldType_FIELD_TYPE_TEXT {
					tables = append(tables, fmt.Sprintf(`create index if not exists %s_m%s on %s(%s, doc)`, t, rank(f.GetMembers(), m.GetName()), t, member(m.GetName())))
				}
			}
			tables = append([]string{fmt.Sprintf(`create table if not exists %s(doc %s not null, ord %s not null%s, primary key (doc, ord))%s`,
				t, x.integer, x.integer, members.String(), x.strictKey)}, tables...)
		}
	}
	i := x.integer
	out = append(out,
		fmt.Sprintf(`create table if not exists cursor(scope %s primary key, rev %s not null, state %s)%s`, x.text, i, x.bytes, x.strict),
		fmt.Sprintf(`create table if not exists doc(n %s, scope %s not null, id %s not null, tenant %s not null, t %s not null, partly %s not null%s, unique (scope, id))%s`, x.key, x.text, x.text, x.text, i, i, columns.String(), x.strict),
		`create index if not exists doc_tenant on doc(scope, tenant, t, id)`,
		`create index if not exists doc_time on doc(scope, t, id)`)
	out = append(append(out, x.tables...), tables...)
	if x.after != nil {
		out = append(out, x.after(x.Tables(s))...)
	}
	return out
}
