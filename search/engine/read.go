package engine

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"slices"
	"strconv"
	"strings"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"atoom.id/search"
	searchv1alpha1 "atoom.id/search/gen/atoom/search/v1alpha1"
	"atoom.id/search/words"
)

const (
	defaultPage   = 50
	largestPage   = 200
	defaultValues = 20
	largestValues = 100
	// arms is how many pairs of a scope and a tenant a query without words asks for one by one, each in the order of its index.
	arms = 32
)

// sql builds a statement: text, and the values of its question marks in their order.
type sql struct {
	b    strings.Builder
	args []any
}

func (q *sql) add(text string, args ...any) *sql {
	q.b.WriteString(text)
	q.args = append(q.args, args...)
	return q
}

func (q *sql) statement() Statement { return Statement{SQL: q.b.String(), Args: q.args} }

func anys[T any](in []T) []any {
	out := make([]any, len(in))
	for i, v := range in {
		out[i] = v
	}
	return out
}

func distinct(in []string) []string { return slices.Compact(slices.Sorted(slices.Values(in))) }

func valuesOf(s *searchv1alpha1.ValueSet) (out []any) {
	for _, v := range s.GetValues() {
		out = append(out, value(v))
	}
	return out
}

// span is a condition on one column: a set or a range.
func (q *sql) span(column string, set *searchv1alpha1.ValueSet, r *searchv1alpha1.Range) *sql {
	if set != nil {
		return q.add(column+` in (`+marksOf(len(set.GetValues()))+`)`, valuesOf(set)...)
	}
	and := ``
	if v := r.GetAtLeast(); v != nil {
		q.add(column+` >= ?`, v.GetInt())
		and = ` and `
	}
	if v := r.GetBelow(); v != nil {
		q.add(and+column+` < ?`, v.GetInt())
	}
	return q
}

const (
	// fewValues is how many values of a set are each looked up for a document. With more, the values of the document are looked up in the
	// set: a document has few, and the time does not grow with the set.
	fewValues = 4
	// longSet is the length of a set from which the documents are asked one by one, and not listed by the values of the set first.
	longSet = 100
)

// longest is the length of the longest set of a filter.
func longest(f *searchv1alpha1.Filter) int {
	n := len(f.GetAnyOf().GetValues())
	for _, m := range f.GetElement().GetMembers() {
		n = max(n, len(m.GetAnyOf().GetValues()))
	}
	return n
}

// where is what a query asks of the document d itself, but its scope and its tenant: the filters and the time. Every part begins with and.
// It reports whether the documents can be read in their order and asked one by one: no list of documents is read first.
func (s *Service) where(q *sql, of *searchv1alpha1.Query, words bool) (walk bool) {
	walk = true
	if of.GetTimeMs() != nil {
		q.add(` and `).span(`d.t`, nil, of.GetTimeMs())
	}
	for _, f := range of.GetFilters() {
		d := s.schema.Field(f.GetField())
		single, several, _ := kind(d)
		if single {
			q.add(` and (`).span(`d.`+column(d), f.GetAnyOf(), f.GetRange()).add(`)`)
			if f.GetNone() {
				q.add(` is not true`)
			}
			continue
		}
		// With words the documents are few and each is asked; without them the documents that have the value are found first. A long list
		// is what a reader may see, so most documents have one of its values: they are asked one by one too, and a page ends early.
		q.add(` and `)
		if f.GetNone() {
			q.add(`not `)
		}
		table := group(s.schema, d)
		if several {
			table = many(s.schema, d)
		}
		each, long := words || f.GetNone() || longest(f) > longSet, longest(f) > fewValues
		walk = walk && each
		switch {
		case each && long && s.x.own != "":
			q.add(`exists (select 1 from ` + strings.ReplaceAll(s.x.own, `{t}`, table) + ` v where `)
		case each:
			q.add(`exists (select 1 from ` + table + ` v where v.doc = d.n and `)
		default:
			q.add(`d.n in (select v.doc from ` + table + ` v where `)
		}
		column := func(name string, set *searchv1alpha1.ValueSet) string {
			if each && len(set.GetValues()) > fewValues {
				return s.x.byDocument + name
			}
			return name
		}
		if several {
			q.span(column(`v.v`, f.GetAnyOf()), f.GetAnyOf(), f.GetRange())
		}
		for i, m := range f.GetElement().GetMembers() {
			if i > 0 {
				q.add(` and `)
			}
			q.span(column(`v.`+member(m.GetMember()), m.GetAnyOf()), m.GetAnyOf(), m.GetRange())
		}
		q.add(`)`)
	}
	return walk
}

// grant is the condition that no query is without: the scopes, and the tenants or every one.
func grant(q *sql, of *searchv1alpha1.Query) {
	scopes, tenants := distinct(of.GetScopes()), distinct(of.GetTenants())
	q.add(`d.scope in (`+marksOf(len(scopes))+`)`, anys(scopes)...)
	if tenants[0] != search.AnyTenant || len(tenants) > 1 {
		q.add(` and d.tenant in (`+marksOf(len(tenants))+`)`, anys(tenants)...)
	}
}

// matches begins a statement with the lists of the documents that the words find: m, and h to hide. It returns how to read the documents d
// with them, up to the conditions that follow.
func (s *Service) matches(q *sql, r words.Expr) (from string) {
	q.add(`with `)
	if len(r.All) == 0 {
		return `doc d where `
	}
	// The index takes a phrase of a query of several groups as its words, own or beside: each place that answers is then asked where the
	// phrase stands, in itself or in a place that is beside it. Where it stands is listed first, once for each such group.
	type phrase struct{ several, others []words.Term }
	var asked []phrase
	if len(r.All) > 1 {
		for _, g := range r.All {
			if several, others := phrases(g); len(several) > 0 {
				asked = append(asked, phrase{several, others})
			}
		}
	}
	question := s.x.syntax.question(r.All)
	// The rows that the conditions are put to: those of the word index that answer the question, or the list of them where a dialect makes
	// one first.
	rows, answers, args := s.x.table, s.x.match, []any{question}
	if len(asked) > 0 && s.x.candidates != "" {
		q.add(`found as materialized (`+s.x.candidates+`), `, question)
		rows, answers, args = `found c`, `true`, nil
	}
	var joins, conditions sql
	for i, p := range asked {
		list := `p` + strconv.Itoa(i)
		q.add(list+`(k) as materialized (`+s.x.stands+`), `, s.x.syntax.text(p.several))
		joins.add(strings.ReplaceAll(s.x.joins, `{p}`, list))
		conditions.add(` and (`)
		if len(p.others) > 0 {
			conditions.add(s.x.holds+` or `, s.x.syntax.anywhere(p.others))
		}
		conditions.add(strings.ReplaceAll(s.x.near, `{p}`, list) + `)`)
	}
	q.add(`m as materialized (select `+s.x.doc+` as doc, min(`+s.x.first+`) as first, count(*) as places from `+rows+joins.b.String()+` where `+answers, args...)
	q.add(conditions.b.String(), conditions.args...)
	q.add(` group by 1), `)
	from = s.x.documents
	if len(r.Not) > 0 {
		q.add(`h as materialized (select distinct `+s.x.doc+` as doc from `+s.x.table+` where `+s.x.match+`), `, s.x.syntax.text(r.Not))
		from += s.x.hidden + ` and `
	}
	return from
}

// ask reads the text of a query.
func (s *Service) ask(q *searchv1alpha1.Query) (words.Expr, error) {
	e, err := s.words.parse(q.GetText(), q.GetLanguages())
	if err != nil {
		return e, search.Refuse("query.text")
	}
	return e, nil
}

// position is where a page ended: the last hit of it, or, in the order of the best match, how many hits came before the next page (t).
// An offset and not a score: a score moves whenever a document that matches is written, and would pass over many hits or repeat them.
type position struct {
	ranked    bool
	t         int64
	scope, id string
}

// token writes a position for a query. It is bound to the query, the build and the position itself, so that no other one passes for it by
// mistake. It is no secret and gives no right: the grant is the query's.
func (s *Service) token(q *searchv1alpha1.Query, p position) ([]byte, error) {
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(q)
	if err != nil {
		return nil, err
	}
	body := binary.BigEndian.AppendUint64(nil, uint64(p.t)) //nolint:gosec // and back
	body = binary.BigEndian.AppendUint16(body, uint16(len(p.scope)))
	body = append(append(body, p.scope...), p.id...)
	h := sha256.New()
	h.Write(s.build)
	h.Write(binary.BigEndian.AppendUint64(nil, uint64(len(b))))
	h.Write(b)
	if p.ranked {
		h.Write([]byte("best match"))
	}
	h.Write(body)
	return append(h.Sum(nil)[:16], body...), nil
}

func (s *Service) position(q *searchv1alpha1.Query, ranked bool, token []byte) (p position, ok bool) {
	const head = 16 + 8 + 2
	if len(token) < head {
		return p, false
	}
	p.ranked = ranked
	p.t = int64(binary.BigEndian.Uint64(token[16:])) //nolint:gosec // as it was written
	n := int(binary.BigEndian.Uint16(token[24:]))
	if len(token) < head+n {
		return p, false
	}
	p.scope, p.id = string(token[head:head+n]), string(token[head+n:])
	want, err := s.token(q, p)
	return p, err == nil && slices.Equal(want, token)
}

const newest = ` order by t desc, scope desc, id desc limit ?`

// Search implements the port.
func (s *Service) Search(ctx context.Context, r *connect.Request[searchv1alpha1.SearchRequest]) (*connect.Response[searchv1alpha1.SearchResponse], error) {
	if err := s.schema.CheckSearch(r.Msg); err != nil {
		return nil, err
	}
	of := r.Msg.GetQuery()
	ask, err := s.ask(of)
	if err != nil {
		return nil, err
	}
	// A query without words has no better match: it is answered newest first.
	ranked := r.Msg.GetOrder() == searchv1alpha1.Order_ORDER_BEST_MATCH && len(ask.All) > 0
	var from *position
	if len(r.Msg.GetPageToken()) > 0 {
		p, ok := s.position(of, ranked, r.Msg.GetPageToken())
		if !ok || ranked && p.t < 0 {
			return nil, search.Refuse("page_token")
		}
		from = &p
	}
	size := int64(r.Msg.GetPageSize())
	if size == 0 {
		size = defaultPage
	}
	size = min(size, largestPage)
	if ranked {
		var offset int64
		if from != nil {
			offset = min(from.t, int64(s.ranked))
		}
		out, err := s.best(ctx, of, ask, offset, size)
		if err != nil {
			return nil, err
		}
		return connect.NewResponse(out), nil
	}
	rows, err := s.db.Read(ctx, s.search(of, ask, from, size+1))
	if err != nil {
		return nil, s.failed(ctx, "Search", err)
	}
	out := &searchv1alpha1.SearchResponse{}
	for i, v := range rows {
		if int64(i) == size {
			last := out.Hits[i-1]
			if out.NextPageToken, err = s.token(of, position{t: last.GetTimeMs(), scope: last.GetScope(), id: last.GetId()}); err != nil {
				return nil, connect.NewError(connect.CodeInternal, err)
			}
			break
		}
		h := &searchv1alpha1.Hit{Scope: str(v[0]), Id: str(v[1]), Tenant: str(v[2]), TimeMs: number(v[3]), PartlySearchable: number(v[4]) != 0}
		if len(ask.All) > 0 {
			h.First, h.Places = &searchv1alpha1.Place{Name: str(v[5]), Position: number(v[6])}, number(v[7])
		}
		out.Hits = append(out.Hits, h)
	}
	return connect.NewResponse(out), nil
}

func (s *Service) search(of *searchv1alpha1.Query, ask words.Expr, last *position, limit int64) Statement {
	q := &sql{}
	after := func() {
		if last != nil {
			q.add(` and d.t <= ? and (d.t, d.scope, d.id) < (?, ?, ?)`, last.t, last.t, last.scope, last.id)
		}
	}
	if len(ask.All) > 0 {
		from := s.matches(q, ask)
		q.add(`r as (select d.n, d.scope, d.id, d.tenant, d.t, d.partly, m.first, m.places from ` + from)
		grant(q, of)
		s.where(q, of, true)
		after()
		q.add(newest+`) select r.scope, r.id, r.tenant, r.t, r.partly, p.name, p.pos, r.places from r left join part p on `+s.x.place+` order by r.t desc, r.scope desc, r.id desc`, limit)
		return q.statement()
	}
	const columns = `select d.scope as scope, d.id as id, d.tenant as tenant, d.t as t, d.partly as partly from doc d where `
	// Pair by pair, the filters stand once in each arm: so only while the database takes that many parameters in one statement.
	scopes, tenants := distinct(of.GetScopes()), distinct(of.GetTenants())
	if len(scopes)*len(tenants) <= arms {
		// Each pair of a scope and a tenant is read in the order of an index, and only as far as the page needs.
		q.add(`select * from (`)
		walk := true
		for i, scope := range scopes {
			for j, tenant := range tenants {
				if i+j > 0 {
					q.add(` union all `)
				}
				q.add(`select * from (`+columns+`d.scope = ?`, scope)
				if tenant != search.AnyTenant {
					q.add(` and d.tenant = ?`, tenant)
				}
				walk = s.where(q, of, false)
				after()
				q.add(` order by d.t desc, d.id desc limit ?) a`, limit)
			}
		}
		q.add(`) u`+newest, limit)
		if len(q.args) <= s.x.params {
			out := q.statement()
			out.Ordered = walk
			return out
		}
		q = &sql{}
	}
	// Once, with the filters once: the largest query of the contract has some 26,000 parameters, which every dialect takes.
	q.add(columns)
	grant(q, of)
	s.where(q, of, false)
	after()
	return q.add(newest, limit).statement()
}

// Facets implements the port.
func (s *Service) Facets(ctx context.Context, r *connect.Request[searchv1alpha1.FacetsRequest]) (*connect.Response[searchv1alpha1.FacetsResponse], error) {
	if err := s.schema.CheckFacets(r.Msg); err != nil {
		return nil, err
	}
	ask, err := s.ask(r.Msg.GetQuery())
	if err != nil {
		return nil, err
	}
	limit := int64(r.Msg.GetLimit())
	if limit == 0 {
		limit = defaultValues
	}
	rows, err := s.db.Read(ctx, s.facets(r.Msg, ask, min(limit, largestValues)))
	if err != nil {
		return nil, s.failed(ctx, "Facets", err)
	}
	out := &searchv1alpha1.FacetsResponse{}
	for _, f := range r.Msg.GetFields() {
		out.Facets = append(out.Facets, &searchv1alpha1.Facet{Field: f})
	}
	for _, v := range rows {
		k, n := number(v[0]), number(v[3])
		if k == 0 {
			out.Documents = n
			continue
		}
		c := &searchv1alpha1.ValueCount{Value: &searchv1alpha1.Value{Kind: &searchv1alpha1.Value_Int{Int: number(v[2])}}, Documents: n}
		if t, ok := v[1].(string); ok {
			c.Value.Kind = &searchv1alpha1.Value_Text{Text: t}
		}
		out.Facets[k-1].Values = append(out.Facets[k-1].Values, c)
	}
	for _, f := range out.Facets {
		slices.SortFunc(f.Values, func(a, b *searchv1alpha1.ValueCount) int {
			return cmp.Or(cmp.Compare(b.Documents, a.Documents), cmp.Compare(a.Value.GetInt(), b.Value.GetInt()), cmp.Compare(a.Value.GetText(), b.Value.GetText()))
		})
	}
	return connect.NewResponse(out), nil
}

// facets counts everything in one statement, so that the counts are of one state: rows of the number of the facet (0 for the documents), a
// text or an int, and the count.
func (s *Service) facets(r *searchv1alpha1.FacetsRequest, ask words.Expr, limit int64) Statement {
	q := &sql{}
	columns := `d.n as n`
	for i, f := range s.schema.Fields() {
		single, _, _ := kind(f)
		if single && slices.ContainsFunc(r.GetFields(), func(x *searchv1alpha1.FacetField) bool { return x.GetField() == f.GetName() }) {
			columns += `, d.` + column(s.schema.Fields()[i])
		}
	}
	from := s.matches(q, ask)
	q.add(`r as materialized (select ` + columns + ` from ` + from)
	grant(q, r.GetQuery())
	s.where(q, r.GetQuery(), len(ask.All) > 0)
	i := s.x.integer
	q.add(`) select cast(0 as ` + i + `) as k, cast(null as text) as s, cast(null as ` + i + `) as i, count(*) as c from r`)
	for k, f := range r.GetFields() {
		d := s.schema.Field(f.GetField())
		single, several, _ := kind(d)
		v, from, count := `v.v`, `r cross join `+many(s.schema, d)+` v where v.doc = r.n`, `count(*)`
		switch {
		case single:
			v, from = `r.`+column(d), `r where r.`+column(d)+` is not null`
		case !several:
			v = `v.` + member(f.GetMember())
			from, count = `r cross join `+group(s.schema, d)+` v where v.doc = r.n and `+v+` is not null`, `count(distinct r.n)`
			d = search.Member(d, f.GetMember())
		}
		s, n := v, `cast(null as `+i+`)`
		if d.GetType() == searchv1alpha1.FieldType_FIELD_TYPE_INT {
			s, n = `cast(null as text)`, v
		}
		q.add(` union all select * from (select cast(? as `+i+`) as k, `+s+` as s, `+n+` as i, `+count+` as c from `+from+` group by `+v+` order by c desc, `+v+` limit ?) a`, int64(k+1), limit)
	}
	return q.statement()
}
