package engine

import (
	"context"
	"errors"
	"iter"
	"math"
	"slices"
	"strings"

	"connectrpc.com/connect"

	"atoom.id/search"
	searchv1alpha1 "atoom.id/search/gen/atoom/search/v1alpha1"
)

// change is what a request leaves of one document. The changes of a request are applied in their order, so only the last put or removal
// counts, with the sets after it; that no statement needs an answer before it follows from this.
type change struct {
	id string
	// put is the document to write, with the sets after it already in its fields. gone is true when the document before is removed: by the
	// put, or by a removal. Without either, fields are set on the document that is there.
	put *searchv1alpha1.Document
	// parts are the texts of put. Their places are made when the document is written, and not kept.
	parts []*searchv1alpha1.Part
	// partly says that a budget left words out beside a place of the put document.
	partly bool
	gone   bool
	fields map[string]*searchv1alpha1.FieldValue
	// early is the first set that came before any put or removal: it misses when the document was not there. late is the first set that
	// came after a removal: it misses whatever was there. Both are places in the request; -1 is none.
	early, late int
	// probe is the statement whose count says whether the document was there.
	probe int
}

// Apply implements the port.
func (s *Service) Apply(ctx context.Context, r *connect.Request[searchv1alpha1.ApplyRequest]) (*connect.Response[searchv1alpha1.ApplyResponse], error) {
	if err := s.schema.CheckApply(r.Msg); err != nil {
		return nil, err
	}
	changes := s.changes(r.Msg.GetChanges())
	if r.Msg.GetExpectRevision() >= math.MaxInt64 {
		return nil, search.Moved()
	}
	expect, scope := int64(r.Msg.GetExpectRevision()), r.Msg.GetScope() //nolint:gosec // checked above
	state := slices.Clip(append([]byte{}, r.Msg.GetNextState()...))     // never nil
	cursor := Statement{SQL: `update cursor set rev = rev + 1, state = ? where scope = ? and rev = ?`, Args: []any{state, scope, expect}, Must: true}
	if expect == 0 {
		cursor = Statement{SQL: `insert into cursor(scope, rev, state) values (?, 1, ?) on conflict do nothing`, Args: []any{scope, state}, Must: true}
	}
	counts, err := s.db.Write(ctx, s.statements(ctx, scope, cursor, changes))
	if errors.Is(err, ErrNoRow) {
		return nil, search.Moved()
	}
	// A refusal that only the making of the statements could find.
	var refused *connect.Error
	if errors.As(err, &refused) {
		return nil, refused
	}
	if err != nil {
		return nil, s.failed(ctx, "Apply", err)
	}
	out := &searchv1alpha1.ApplyResponse{Revision: r.Msg.GetExpectRevision() + 1, AbsentIds: absent(changes, counts)}
	for _, c := range changes {
		if c.put != nil && c.partly {
			out.PartlySearchableIds = append(out.PartlySearchableIds, c.id)
		}
	}
	return connect.NewResponse(out), nil
}

// heldBytes is how much of the statements that run last is collected before it is written: enough for FTS5 to write its rows together, and
// no more, whatever the size of the request.
const heldBytes = 8 << 20

// statements makes the statements of a write as they are taken: the places of one document at a time. It notes in each change what the
// answer needs.
func (s *Service) statements(ctx context.Context, scope string, cursor Statement, changes []*change) iter.Seq2[Statement, error] {
	return func(yield func(Statement, error) bool) {
		n, stopped := 0, false // the statements taken so far
		emit := func(list ...Statement) bool {
			for _, x := range list {
				if stopped || !yield(x, nil) {
					stopped = true
					return false
				}
				n++
			}
			return true
		}
		var last []Statement
		held := 0
		flush := func() bool {
			ok := emit(last...)
			clear(last)
			last, held = last[:0], 0
			return ok
		}
		// An Apply of several documents is held to a bound of what it writes; one of one document never is, so that each document can be
		// written. The words are known only when the places are made, so what is over the bound ends the transaction, and nothing of it
		// stays.
		documents, total := 0, 0
		for _, c := range changes {
			if c.put != nil || c.fields != nil {
				documents++
			}
		}
		over := func(n int) bool {
			if total += n; documents <= 1 || total <= s.requestBytes {
				return false
			}
			yield(Statement{}, search.Refuse("changes"))
			return true
		}
		emit(cursor)
		emit(s.dropAll(scope, changes)...)
		for _, c := range changes {
			c.probe = n
			if c.gone {
				emit(Statement{SQL: `delete from doc where scope = ? and id = ?`, Args: []any{scope, c.id}})
			} else {
				emit(s.update(scope, c))
			}
			if stopped {
				return
			}
			if c.put != nil {
				places, partly, err := s.words.places(ctx, c.parts)
				if err != nil {
					yield(Statement{}, err)
					return
				}
				c.partly = partly
				if over(wordBytes(places) + valueBytes(c.put.GetFields())) {
					return
				}
				emit(s.insert(scope, c.put, partly))
				for i := range places {
					now, end := s.x.put(int64(i), places[i])
					places[i] = place{}
					for _, list := range [][]Statement{now, end} {
						for j := range list {
							list[j].Args = append(list[j].Args, scope, c.id)
						}
					}
					for _, x := range end {
						held += size(x)
					}
					last = append(last, end...)
					if !emit(now...) || held >= heldBytes && !flush() {
						return
					}
				}
				emit(s.values(scope, c.id, c.put.GetFields())...)
			}
			if c.fields != nil {
				if over(valueBytes(c.fields)) {
					return
				}
				emit(s.values(scope, c.id, c.fields)...)
			}
		}
		flush()
	}
}

// wordBytes is what the places of a document count for search.RequestBytes: search.PlaceCount for each, and what is written of its words.
// That is each word as written, each different base form of the words of a place, once for the place, and the words beside it.
func wordBytes(places []place) (n int) {
	forms := map[string]bool{}
	for _, p := range places {
		n += search.PlaceCount
		clear(forms)
		for _, t := range p.words {
			n += len(t.Exact) + search.WordBytes
			for _, f := range t.Forms {
				if !forms[f] {
					forms[f] = true
					n += len(f) + search.WordBytes
				}
			}
		}
		for _, list := range [][]string{p.beside.written, p.beside.forms} {
			for _, k := range list {
				n += len(k) + search.WordBytes
			}
		}
	}
	return n
}

// valueBytes is what the values of fields count for search.RequestBytes: search.ValueCount for each value, of a field or of a member of
// an element, and the bytes of its text.
func valueBytes(fields map[string]*searchv1alpha1.FieldValue) (n int) {
	count := func(v *searchv1alpha1.Value) { n += search.ValueCount + len(v.GetText()) }
	for _, f := range fields {
		for _, v := range f.GetValues() {
			count(v)
		}
		for _, e := range f.GetElements() {
			for _, v := range e.GetMembers() {
				count(v)
			}
		}
	}
	return n
}

// size is the bytes of the texts of a statement's values.
func size(x Statement) (n int) {
	for _, a := range x.Args {
		if t, ok := a.(string); ok {
			n += len(t)
		}
	}
	return n
}

// changes brings the changes of a request to one for each document, in the order in which the documents are named first.
func (s *Service) changes(all []*searchv1alpha1.Change) (out []*change) {
	byID := map[string]*change{}
	of := func(id string) *change {
		c := byID[id]
		if c == nil {
			c = &change{id: id, early: -1, late: -1}
			byID[id] = c
			out = append(out, c)
		}
		return c
	}
	for i, x := range all {
		switch k := x.GetKind().(type) {
		case *searchv1alpha1.Change_Put:
			c := of(k.Put.GetId())
			c.gone, c.fields, c.parts = true, nil, k.Put.GetParts()
			c.put = &searchv1alpha1.Document{Id: k.Put.GetId(), Tenant: k.Put.GetTenant(), TimeMs: k.Put.GetTimeMs(), Fields: map[string]*searchv1alpha1.FieldValue{}}
			merge(c.put.Fields, k.Put.GetFields())
		case *searchv1alpha1.Change_RemoveId:
			c := of(k.RemoveId)
			c.gone, c.put, c.fields, c.parts = true, nil, nil, nil
		case *searchv1alpha1.Change_Set:
			c := of(k.Set.GetId())
			switch {
			case c.put != nil:
				merge(c.put.Fields, k.Set.GetFields())
			case c.gone:
				if c.late < 0 {
					c.late = i
				}
			default:
				if c.early < 0 {
					c.early, c.fields = i, map[string]*searchv1alpha1.FieldValue{}
				}
				merge(c.fields, k.Set.GetFields())
			}
		}
	}
	return out
}

func merge(to, from map[string]*searchv1alpha1.FieldValue) {
	for n, v := range from {
		to[n] = v
	}
}

// absent names the documents that a set did not find, in the order of the sets.
func absent(changes []*change, counts []int64) (out []string) {
	type miss struct {
		at int
		id string
	}
	var all []miss
	for _, c := range changes {
		switch {
		case c.early >= 0 && counts[c.probe] == 0:
			all = append(all, miss{c.early, c.id})
		case c.late >= 0:
			all = append(all, miss{c.late, c.id})
		}
	}
	slices.SortFunc(all, func(a, b miss) int { return a.at - b.at })
	for _, m := range all {
		out = append(out, m.id)
	}
	return out
}

// marksOf gives n question marks.
func marksOf(n int) string { return strings.TrimSuffix(strings.Repeat("?, ", n), ", ") }

// dropAll removes the words and the values of every document that is removed or replaced, and the fields that are set.
func (s *Service) dropAll(scope string, changes []*change) (out []Statement) {
	var gone []any
	set := map[string][]any{}
	for _, c := range changes {
		if c.gone {
			gone = append(gone, c.id)
			continue
		}
		for n := range c.fields {
			set[n] = append(set[n], c.id)
		}
	}
	in := func(ids []any) (string, []any) {
		return `d.scope = ? and d.id in (` + marksOf(len(ids)) + `))`, append([]any{scope}, ids...)
	}
	if len(gone) > 0 {
		cond, args := in(gone)
		for _, q := range s.x.drop {
			out = append(out, Statement{SQL: q + cond, Args: args})
		}
	}
	for _, f := range s.schema.Fields() {
		ids := slices.Concat(gone, set[f.GetName()])
		single, several, _ := kind(f)
		if single || len(ids) == 0 {
			continue
		}
		table := group(s.schema, f)
		if several {
			table = many(s.schema, f)
		}
		cond, args := in(ids)
		out = append(out, Statement{SQL: `delete from ` + table + ` where doc in (select d.n from doc d where ` + cond, Args: args})
	}
	return out
}

func value(v *searchv1alpha1.Value) any {
	switch k := v.GetKind().(type) {
	case *searchv1alpha1.Value_Text:
		return k.Text
	case *searchv1alpha1.Value_Int:
		return k.Int
	}
	return nil
}

// one is the value of a field that has one, or nil.
func one(v *searchv1alpha1.FieldValue) any {
	if len(v.GetValues()) == 0 {
		return nil
	}
	return value(v.GetValues()[0])
}

// update sets the fields of one value on a document that is there; its count says whether it is.
func (s *Service) update(scope string, c *change) Statement {
	set, args := `t = t`, []any{}
	for _, f := range s.schema.Fields() {
		if single, _, _ := kind(f); !single {
			continue
		}
		if v, ok := c.fields[f.GetName()]; ok {
			set += `, ` + column(f) + ` = ?`
			args = append(args, one(v))
		}
	}
	return Statement{SQL: `update doc set ` + set + ` where scope = ? and id = ?`, Args: append(args, scope, c.id)}
}

func (s *Service) insert(scope string, d *searchv1alpha1.Document, partly bool) Statement {
	mark := int64(0)
	if partly {
		mark = 1
	}
	columns, args := `scope, id, tenant, t, partly`, []any{scope, d.GetId(), d.GetTenant(), d.GetTimeMs(), mark}
	for _, f := range s.schema.Fields() {
		if single, _, _ := kind(f); single {
			if v := one(d.GetFields()[f.GetName()]); v != nil {
				columns += `, ` + column(f)
				args = append(args, v)
			}
		}
	}
	return Statement{SQL: `insert into doc(` + columns + `) values (` + marksOf(len(args)) + `)`, Args: args}
}

// values writes the fields of several values and the groups of a document.
func (s *Service) values(scope, id string, fields map[string]*searchv1alpha1.FieldValue) (out []Statement) {
	rows := func(table string, types []string, args []any) {
		row := `(`
		columns := ``
		for i, t := range types {
			if i > 0 {
				row += `, `
			}
			row += `cast(? as ` + t + `)`
			columns += `, x.column` + string(rune('1'+i))
		}
		n := len(args) / len(types)
		out = append(out, Statement{SQL: `insert into ` + table + ` select d.n` + columns + ` from doc d cross join (values ` +
			strings.TrimSuffix(strings.Repeat(row+`), `, n), `, `) + `) x where ` + at, Args: append(args, scope, id)})
	}
	for _, f := range s.schema.Fields() {
		v := fields[f.GetName()]
		switch _, several, grouped := kind(f); {
		case several && len(v.GetValues()) > 0:
			var args []any
			for _, x := range v.GetValues() {
				if y := value(x); !slices.Contains(args, y) {
					args = append(args, y)
				}
			}
			rows(many(s.schema, f)+`(doc, v)`, []string{s.x.cast(f)}, args)
		case grouped && len(v.GetElements()) > 0:
			columns, types := `(doc, ord`, []string{s.x.integer}
			for _, m := range f.GetMembers() {
				columns += `, ` + member(m.GetName())
				types = append(types, s.x.cast(m))
			}
			var args []any
			for i, e := range v.GetElements() {
				args = append(args, int64(i))
				for _, m := range f.GetMembers() {
					args = append(args, value(e.GetMembers()[m.GetName()]))
				}
			}
			rows(group(s.schema, f)+columns+`)`, types, args)
		}
	}
	return out
}

func (x *Dialect) cast(f *searchv1alpha1.FieldDeclaration) string {
	if f.GetType() == searchv1alpha1.FieldType_FIELD_TYPE_TEXT {
		return "text"
	}
	return x.integer
}
