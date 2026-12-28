package engine

import (
	"cmp"
	"context"
	"math"
	"slices"
	"strconv"

	"connectrpc.com/connect"

	searchv1alpha1 "atoom.id/search/gen/atoom/search/v1alpha1"
	"atoom.id/search/words"
)

// ORDER_BEST_MATCH (docs/search-port.md, "The order") is BM25 (Robertson and Zaragoza) over what the search holds already. The things of
// a query are its words, phrases and beginnings that are not hidden. For each ranked document, the database counts the places that hold
// each thing in their own words, and the words of the places that hold any. All that the score is made of comes from the documents that
// are ranked, which the grant and the filters have admitted: nothing of another document is in it.
//
// The database counts and Go computes: so the two databases cannot differ in arithmetic, and neither's own ranking function, which
// weighs a word by all that the index holds, is used.
const (
	k1 = 1.2  // how soon more places with a thing count no more
	b  = 0.75 // how much a longer text counts against it
)

// scored is one document that is ranked.
type scored struct {
	hit   *searchv1alpha1.Hit
	score float64
	words int64   // the words of its places that hold a thing of the query
	holds []int64 // for each thing, how many of its places hold it
}

// ranking is the statement that reads the newest documents that match, at most one more than are ranked, with what their score is made
// of. Its columns are those of a hit, then the words, and then one count for each thing. The first matching place holds a thing in its
// own words, so it is among the places that are read: its name and position need no join of its own, which a planner that knows nothing
// of the tables may answer by reading all places.
func (s *Service) ranking(of *searchv1alpha1.Query, ask words.Expr) Statement {
	things := slices.Concat(ask.All...)
	q := &sql{}
	from := s.matches(q, ask)
	q.add(`newest as materialized (select d.n, d.scope, d.id, d.tenant, d.t, d.partly, m.first, m.places from ` + from)
	grant(q, of)
	s.where(q, of, true)
	q.add(` order by d.t desc, d.scope desc, d.id desc limit ?), `, int64(s.ranked)+1)
	const columns = `k.n, k.scope, k.id, k.tenant, k.t, k.partly, k.first, k.places`
	q.add(`r as (select ` + columns + `, max(case when ` + s.x.first + ` = k.first then c.name end) as name, max(case when ` + s.x.first +
		` = k.first then c.pos end) as pos, sum(` + s.x.words + `) as words`)
	for i, t := range things {
		q.add(`, sum(case when `+s.x.held+` then 1 else 0 end) as w`+strconv.Itoa(i), s.x.syntax.text([]words.Term{t}))
	}
	q.add(` from (select * from newest) `+s.x.ranked+` where `+s.x.held+` group by `+columns+`) `, s.x.syntax.text(things))
	q.add(`select r.scope, r.id, r.tenant, r.t, r.partly, r.name, r.pos, r.places, r.words`)
	for i := range things {
		q.add(`, r.w` + strconv.Itoa(i))
	}
	q.add(` from r`)
	return q.statement()
}

// best is Search in the order of the best match, from the offset-th document of that order on.
func (s *Service) best(ctx context.Context, of *searchv1alpha1.Query, ask words.Expr, offset, size int64) (*searchv1alpha1.SearchResponse, error) {
	rows, err := s.db.Read(ctx, s.ranking(of, ask))
	if err != nil {
		return nil, s.failed(ctx, "Search", err)
	}
	all := make([]scored, len(rows))
	for i, v := range rows {
		all[i] = scored{hit: &searchv1alpha1.Hit{Scope: str(v[0]), Id: str(v[1]), Tenant: str(v[2]), TimeMs: number(v[3]), PartlySearchable: number(v[4]) != 0,
			First: &searchv1alpha1.Place{Name: str(v[5]), Position: number(v[6])}, Places: number(v[7])}, words: number(v[8])}
		for _, n := range v[9:] {
			all[i].holds = append(all[i].holds, number(n))
		}
	}
	// Newest first: it is what is ranked of more, and the order of equal scores.
	slices.SortFunc(all, func(x, y scored) int {
		return cmp.Or(cmp.Compare(y.hit.TimeMs, x.hit.TimeMs), cmp.Compare(y.hit.Scope, x.hit.Scope), cmp.Compare(y.hit.Id, x.hit.Id))
	})
	out := &searchv1alpha1.SearchResponse{}
	if len(all) > s.ranked {
		all, out.RankingCut = all[:s.ranked], true
	}
	score(all)
	slices.SortStableFunc(all, func(x, y scored) int { return cmp.Compare(y.score, x.score) })
	end := min(offset+size, int64(len(all)))
	for _, d := range all[min(offset, end):end] {
		out.Hits = append(out.Hits, d.hit)
	}
	if end < int64(len(all)) {
		if out.NextPageToken, err = s.token(of, position{ranked: true, t: end}); err != nil {
			return nil, connect.NewError(connect.CodeInternal, err)
		}
	}
	return out, nil
}

// score gives each document its score among these. A thing that fewer of them have weighs more; more places with it add less and less; a
// document of more words than the others counts each less.
func score(all []scored) {
	if len(all) == 0 {
		return
	}
	n, total := float64(len(all)), int64(0)
	have := make([]int64, len(all[0].holds))
	for _, d := range all {
		total += d.words
		for i, f := range d.holds {
			if f > 0 {
				have[i]++
			}
		}
	}
	weight := make([]float64, len(have))
	for i, h := range have {
		weight[i] = math.Log(1 + (n-float64(h)+0.5)/(float64(h)+0.5))
	}
	mean := max(float64(total)/n, 1)
	for j := range all {
		d := &all[j]
		long := float64(k1 * float64(1-b+float64(b*float64(d.words)/mean)))
		for i, f := range d.holds {
			if f > 0 {
				d.score += float64(weight[i] * float64(f) * (k1 + 1) / (float64(f) + long))
			}
		}
	}
}
