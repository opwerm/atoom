package conformance

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"

	searchv1alpha1 "atoom.id/search/gen/atoom/search/v1alpha1"
)

// vocabulary has words with their other forms, words of two languages, words that begin alike, and pieces that are not words.
var vocabulary = strings.Fields(`the contract contracts contractor contracting contracten huurcontract invoice invoices invoiced paid pays pay boek boeken book books booked house houses huis huizen
	fiets fietsen kan kunnen die dies died man men mannen rekening rekeningen договор договоры договора договорённости счет счёт счета квитанция квитанции платеж платежи платежей дом дома мой мои йод
	Straße strasse STRASSE Łódź lodz ΟΔΟΣ οδός été ete e-mail e mail a_b@x.org O'Neil o neil x² №7 7 2026 20261224 1.5e3 ﬁn fin co coffee cof OR or AND NOT NEAR exact forms en:contract ' " \ : * ( ) & | !
	日本語 テスト 😀 ß æsir aesir running runs ran run runner`)

func random(r *run) {
	seed := r.seed()
	r.note = fmt.Sprintf("seed %d", seed)
	g := rand.New(rand.NewPCG(uint64(seed), 1))                //nolint:gosec // a test that can be repeated
	zipf := rand.NewZipf(g, 1.1, 6, uint64(len(vocabulary)-1)) //nolint:gosec // not negative
	word := func() string { return vocabulary[zipf.Uint64()] }
	pick := func(from ...string) string { return from[g.IntN(len(from))] }
	some := func(n int) string {
		var s []string
		for range n {
			s = append(s, word())
		}
		return strings.Join(s, pick(" ", " ", ", ", "\n"))
	}
	tenants, kinds, labels := []string{"t1", "t2", "t3", "Т4"}, []string{"mail", "pdf", "audio", "Zed", "été", "яблоко", ""}, []string{"a", "b", "c", "Ж", "ü", "B"}
	scopes := []string{"r1", "r2", "r3"}
	randomFields := func() fields {
		f := fields{}
		if g.IntN(5) > 0 {
			f["kind"] = texts(pick(kinds...))
		}
		if g.IntN(5) > 0 {
			f["size"] = ints(int64(g.IntN(12)) - 3)
		}
		if g.IntN(2) > 0 {
			f["due"] = ints(int64(g.IntN(50)))
		}
		l, n, m := &searchv1alpha1.FieldValue{}, &searchv1alpha1.FieldValue{}, &searchv1alpha1.FieldValue{}
		for range g.IntN(4) {
			l.Values = append(l.Values, text(pick(labels...)))
			n.Values = append(n.Values, integer(int64(g.IntN(5))))
			x := members{"folder": text(pick("inbox", "work", "trash"))}
			if g.IntN(4) > 0 {
				x["seen"] = integer(int64(g.IntN(2)))
			}
			if g.IntN(4) > 0 {
				x["flagged"] = integer(int64(g.IntN(2)))
			}
			m.Elements = append(m.Elements, &searchv1alpha1.Element{Members: x})
		}
		f["label"], f["number"], f["membership"] = l, n, m
		return f
	}
	randomDoc := func(id string) *searchv1alpha1.Document {
		d := &searchv1alpha1.Document{Id: id, Tenant: pick(tenants...), TimeMs: int64(g.IntN(150)), Fields: randomFields()}
		// Some documents have names, some several texts, and some both.
		for p := range g.IntN(6) {
			name := pick("page", "second", "from", "to")
			t := some(1 + g.IntN(40))
			if name == "from" || name == "to" {
				t = some(1 + g.IntN(4))
				if g.IntN(30) == 0 { // more names than the budget of the kit's declaration keeps beside a place
					t = some(40 + g.IntN(60))
				}
			}
			switch g.IntN(150) {
			case 0: // over the cut by its words
				t = some(3990+g.IntN(20)) + " " + some(g.IntN(5000))
			case 1: // over the cut by the repeats of one word
				t = some(5) + " " + strings.Repeat(word()+" ", 250+g.IntN(20)) + some(20)
			case 2, 3, 4: // several pieces, each small: a word that fills them stands every other time
				var b strings.Builder
				for range 256 + g.IntN(400) {
					b.WriteString("filler " + some(1) + " ")
				}
				t = b.String()
			}
			d.Parts = append(d.Parts, &searchv1alpha1.Part{Name: name, Position: int64(p), Text: t, Language: pick("", "", "en", "nl", "ru", "xx")})
		}
		return d
	}
	const docs = 500 // in each scope
	id := func() string { return fmt.Sprint("d", g.IntN(docs+20)) }
	for _, s := range scopes {
		for at := 0; at < docs; at += 100 {
			var cs []*searchv1alpha1.Change
			for i := at; i < at+100; i++ {
				cs = append(cs, put(randomDoc(fmt.Sprint("d", i))))
			}
			r.apply(s, cs...)
		}
		for range 6 { // replaced, changed and removed in one request, some of them more than once
			var cs []*searchv1alpha1.Change
			for range 60 {
				switch g.IntN(4) {
				case 0:
					cs = append(cs, put(randomDoc(id())))
				case 1:
					cs = append(cs, remove(id()))
				default:
					f := randomFields()
					for _, name := range []string{"kind", "size", "label", "membership", "number"} {
						if len(f) > 1 && g.IntN(2) == 0 {
							delete(f, name)
						}
					}
					cs = append(cs, set(id(), f))
				}
			}
			r.apply(s, cs...)
		}
	}

	term := func() string {
		w := word()
		switch g.IntN(12) {
		case 0, 1:
			return `"` + w + " " + word() + `"`
		case 2:
			return `"` + w + `"`
		case 3, 4:
			letters := []rune(w)
			return string(letters[:min(len(letters), 2+g.IntN(5))]) + "*"
		case 5:
			return w + "-" + word()
		}
		return w
	}
	randomText := func() string {
		if g.IntN(25) == 0 { // any signs at all
			var b strings.Builder
			for range 1 + g.IntN(20) {
				b.WriteString(pick(`"`, `-`, `*`, " ", "OR", "a", "contract", "'", `\`, "(", ")", ":", "&", "\u00a0", "ß", "\x00", "|", "<->"))
			}
			return b.String()
		}
		s := term()
		for range g.IntN(3) {
			s += pick(" ", " ", " OR ", " -", " -", "  ") + term()
		}
		return s
	}
	randomFilter := func() *searchv1alpha1.Filter {
		var f *searchv1alpha1.Filter
		a := int64(g.IntN(10)) - 3
		switch g.IntN(7) {
		case 0:
			f = anyOf("kind", text(pick(kinds...)), text(pick(kinds...)))
		case 1:
			f = anyOf("label", text(pick(labels...)))
		case 2:
			f = between("size", integer(a), integer(a+int64(g.IntN(5))))
		case 3:
			f = between("due", nil, integer(int64(g.IntN(50))))
		case 4:
			f = anyOf("number", integer(int64(g.IntN(5))), integer(int64(g.IntN(5))))
		case 5:
			f = element("membership", memberIs("folder", text(pick("inbox", "work", "trash"))), memberIs("seen", integer(int64(g.IntN(2)))))
		default:
			f = element("membership", memberIn("flagged", integer(1), nil))
		}
		f.None = g.IntN(3) == 0
		return f
	}
	queries := r.o.Queries
	if queries == 0 {
		queries = 600
	}
	hits, without, refused := 0, 0, 0
	for range queries {
		q := r.query("", []string{"*"}, scopes[g.IntN(3)])
		if g.IntN(3) == 0 {
			q.Scopes = append(q.Scopes, r.scope(scopes[g.IntN(3)]))
		}
		if g.IntN(3) > 0 {
			q.Tenants = slices.Clone(tenants[g.IntN(4):])[:1]
			if g.IntN(3) == 0 {
				q.Tenants = append(q.Tenants, pick(tenants...), "nobody")
			}
		}
		if g.IntN(8) > 0 {
			q.Text = randomText()
		}
		if g.IntN(4) == 0 {
			q.Languages = [][]string{{"en"}, {"nl"}, {"ru"}, {"nl", "en"}}[g.IntN(4)]
		}
		for range g.IntN(3) {
			q.Filters = append(q.Filters, randomFilter())
		}
		if g.IntN(5) == 0 {
			q.TimeMs = &searchv1alpha1.Range{AtLeast: integer(int64(g.IntN(80)))}
			if g.IntN(2) == 0 {
				q.TimeMs.Below = integer(int64(80 + g.IntN(80)))
			}
		}
		before := len(r.errs)
		n := len(r.same(q, []int32{3, 0, 200}[g.IntN(3)]))
		if g.IntN(2) == 0 {
			r.same(q, []int32{7, 0, 200}[g.IntN(3)], bestOrder)
		}
		f := r.sameFacets(&searchv1alpha1.FacetsRequest{Query: q, Limit: []int32{0, 2, 100}[g.IntN(3)], Fields: []*searchv1alpha1.FacetField{{Field: "kind"}, {Field: "size"}, {Field: "label"},
			{Field: "number"}, {Field: "membership", Member: "folder"}, {Field: "membership", Member: "seen"}}})
		r.sameMark(&searchv1alpha1.MarkRequest{Query: q.GetText(), Languages: q.GetLanguages(), Text: some(30), Language: pick("", "en", "nl"), Part: pick("", "page", "from")})
		if hits += n; n == 0 {
			without++
		}
		if f.GetFacets() == nil {
			refused++
		}
		if len(r.errs) > before {
			r.errorf("seed %d", seed)
		}
		if len(r.errs) >= 12 {
			return
		}
	}
	r.note = fmt.Sprintf("seed %d: %d queries with %d hits; %d found nothing, %d of them refused", seed, queries, hits, without, refused)
	if hits < queries || without > queries*3/4 {
		r.errorf("the random case is weak: %s", r.note)
	}
}
