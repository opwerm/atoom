package conformance

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"atoom.id/common/codec"
	"atoom.id/common/refusal"
	"atoom.id/search"
	searchv1alpha1 "atoom.id/search/gen/atoom/search/v1alpha1"
	"atoom.id/search/words"
)

var cases = []testCase{
	{"capabilities_name_the_engine_and_the_build", capabilities},
	{"a_cursor_begins_at_0_and_moves_by_1", cursorMoves},
	{"another_revision_is_refused_and_writes_nothing", cursorRefuses},
	{"of_many_writers_at_one_revision_one_wins", writersRace},
	{"a_put_replaces_the_whole_document", putReplaces},
	{"a_set_replaces_fields_and_leaves_the_texts", setReplaces},
	{"the_changes_of_a_request_keep_their_order", changesInOrder},
	{"one_bad_change_refuses_the_whole_request", badChanges},
	{"a_reader_sees_a_whole_apply_or_none_of_it", wholeApply},
	{"a_query_names_its_scopes_and_tenants", grantIsMandatory},
	{"nothing_of_another_tenant_or_scope_is_told", grantHolds},
	{"words_are_folded", wordsFolded},
	{"a_phrase_is_as_written_and_in_order", phrases},
	{"the_beginning_of_a_word", beginnings},
	{"or_joins_two_things", ors},
	{"words_of_two_texts_do_not_meet", onePlace},
	{"words_meet_across_the_names_and_one_text", namesAndTexts},
	{"the_place_and_the_count_of_a_hit", placesOfAHit},
	{"words_of_a_long_text_meet_across_its_cuts", longTexts},
	{"a_budget_marks_a_document_partly_searchable", budgets},
	{"a_document_and_a_request_are_bounded", bounds},
	{"the_base_forms_count_against_a_request", baseForms},
	{"many_names_stay_whole", manyNames},
	{"a_phrase_beside_a_document_of_many_places", manyPlaces},
	{"a_minus_hides_the_whole_document", minus},
	{"a_query_with_nothing_to_look_for", nothingToLookFor},
	{"signs_in_a_query_mean_nothing_to_the_database", signs},
	{"a_long_part_is_cut", cuts},
	{"a_word_that_is_there_a_thousand_times", manyTimes},
	{"word_forms_and_languages", languages},
	{"an_exact_part_is_found_as_written", exactParts},
	{"a_document_with_no_part_is_found_by_its_fields", noText},
	{"filters_on_fields", filtersOnFields},
	{"filters_on_groups", filtersOnGroups},
	{"the_largest_filters_beside_any_grant", largestFilters},
	{"what_is_not_declared_is_refused", undeclared},
	{"facets_count_documents", facets},
	{"pages_hold_every_document_once", pagesCase},
	{"a_page_token_is_for_its_query", tokens},
	{"marks_are_in_the_text_as_sent", marks},
	{"the_best_match_comes_first", bestMatch},
	{"the_best_match_ranks_the_newest_that_match", bestMatchIsBounded},
	{"erase_changes_no_answer", erase},
	{"the_same_answers_as_the_model", random},
}

func capabilities(r *run) {
	c, err := r.c.Write.Capabilities(r.ctx, connect.NewRequest(&searchv1alpha1.CapabilitiesRequest{}))
	r.must("Capabilities", err)
	if c.Msg.GetEngine() == "" || len(c.Msg.GetBuild()) == 0 {
		r.errorf("the engine is %q and the build has %d bytes", c.Msg.GetEngine(), len(c.Msg.GetBuild()))
	}
	want, _ := r.m.Capabilities(r.ctx, nil)
	if got, bound := c.Msg.GetDocumentBesideBytes(), want.Msg.GetDocumentBesideBytes(); got != bound {
		r.errorf("a document keeps %d bytes beside its places, want %d", got, bound)
	}
	if got, bound := c.Msg.GetRequestBytes(), want.Msg.GetRequestBytes(); got != bound {
		r.errorf("an Apply of several documents writes %d bytes of words, want %d", got, bound)
	}
	if !slices.Equal(slices.Sorted(slices.Values(c.Msg.GetLanguages())), slices.Sorted(slices.Values(want.Msg.GetLanguages()))) {
		r.errorf("the languages are %v: is the driver started under the kit's declaration?", c.Msg.GetLanguages())
	}
	if got, bound := c.Msg.GetRankedDocuments(), want.Msg.GetRankedDocuments(); got != bound {
		r.errorf("the best match ranks %d documents, want %d", got, bound)
	}
}

func (r *run) cursor(short string) *searchv1alpha1.Cursor {
	c, err := r.c.Write.GetCursor(r.ctx, connect.NewRequest(&searchv1alpha1.GetCursorRequest{Scope: r.scope(short)}))
	r.must("GetCursor", err)
	return c.Msg.GetCursor()
}

func cursorMoves(r *run) {
	if c := r.cursor("s"); c.GetRevision() != 0 || len(c.GetState()) != 0 {
		r.errorf("a scope nobody wrote is at %v", c)
	}
	for i, state := range [][]byte{{}, []byte("where I am\x00\xff"), bytes.Repeat([]byte{7}, search.MaxState), {}} {
		a, err := r.c.Write.Apply(r.ctx, connect.NewRequest(&searchv1alpha1.ApplyRequest{Scope: r.scope("s"), ExpectRevision: uint64(i), NextState: state}))
		r.must("an Apply without changes", err)
		if c := r.cursor("s"); a.Msg.GetRevision() != uint64(i+1) || c.GetRevision() != uint64(i+1) || !bytes.Equal(c.GetState(), state) {
			r.errorf("after Apply %d: it answers %d, and the cursor is at %d with a state of %d bytes, want %d", i+1, a.Msg.GetRevision(), c.GetRevision(), len(c.GetState()), len(state))
		}
	}
	if c := r.cursor("other"); c.GetRevision() != 0 {
		r.errorf("another scope moved to %d", c.GetRevision())
	}
	_, err := r.c.Write.GetCursor(r.ctx, connect.NewRequest(&searchv1alpha1.GetCursorRequest{}))
	r.refused("GetCursor of no scope", err, connect.CodeInvalidArgument, search.ReasonArgument, "scope")
}

func cursorRefuses(r *run) {
	try := func(revision uint64) {
		_, err := r.c.Write.Apply(r.ctx, connect.NewRequest(&searchv1alpha1.ApplyRequest{Scope: r.scope("s"), ExpectRevision: revision, NextState: []byte("no"),
			Changes: []*searchv1alpha1.Change{remove("a"), put(doc("b", 1, nil, "beta"))}}))
		r.refused(fmt.Sprint("Apply at ", revision), err, connect.CodeAborted, search.ReasonVersion, "expect_revision")
	}
	try(1)
	r.finds("", "")
	r.apply("s", put(doc("a", 1, nil, "alpha")))
	r.apply("s")
	for _, revision := range []uint64{0, 1, 3, 1 << 63, ^uint64(0)} {
		try(revision)
	}
	r.finds("", "a")
	if c := r.cursor("s"); c.GetRevision() != 2 || string(c.GetState()) != "state 2" {
		r.errorf("a refused Apply moved the cursor to %v", c)
	}
}

func writersRace(r *run) {
	const writers = 8
	for round := range uint64(5) {
		var wg sync.WaitGroup
		won := make([]bool, writers)
		for w := range writers {
			wg.Go(func() {
				_, err := r.c.Write.Apply(r.ctx, connect.NewRequest(&searchv1alpha1.ApplyRequest{Scope: r.scope("s"), ExpectRevision: round,
					Changes: []*searchv1alpha1.Change{put(doc("a", 1, nil, fmt.Sprintf("writer%d round%d", w, round))), put(doc(fmt.Sprint("w", w, "r", round), 0, nil, "mine"))}}))
				if won[w] = err == nil; err != nil {
					r.refused("an Apply that lost", err, connect.CodeAborted, search.ReasonVersion, "expect_revision")
				}
			})
		}
		wg.Wait()
		r.ids["s"] = map[string]bool{"a": true}
		n, who := 0, 0
		for w, ok := range won {
			if ok {
				n, who = n+1, w
			}
		}
		if n != 1 {
			r.fatalf("round %d: %d of %d writers at one revision won", round, n, writers)
		}
		// The model follows the one that won.
		_, err := r.m.Apply(r.ctx, connect.NewRequest(&searchv1alpha1.ApplyRequest{Scope: r.scope("s"), ExpectRevision: round,
			Changes: []*searchv1alpha1.Change{put(doc("a", 1, nil, fmt.Sprintf("writer%d round%d", who, round))), put(doc(fmt.Sprint("w", who, "r", round), 0, nil, "mine"))}}))
		r.must("the model", err)
		r.finds(fmt.Sprintf("writer%d round%d", who, round), "a")
		if hits := r.same(r.query("", []string{"*"}, "s"), 0); uint64(len(hits)) != round+2 {
			r.errorf("round %d: %d documents, want %d", round, len(hits), round+2)
		}
	}
	for i := range 5 {
		for w := range writers {
			r.ids["s"][fmt.Sprint("w", w, "r", i)] = true
		}
	}
}

func putReplaces(r *run) {
	r.apply("s", put(doc("a", 5, fields{"kind": texts("mail"), "size": ints(7), "label": texts("x", "y"), "membership": elements(members{"folder": text("inbox")})}, "first page", "second page")))
	r.finds("second", "a")
	r.finds("", "a", anyOf("label", text("y")))
	r.apply("s", put(doc("a", 5, fields{"kind": texts("pdf")}, "third page")))
	r.finds("second", "")
	r.finds("first", "")
	r.finds("third", "a")
	r.finds("page", "a")
	r.finds("", "", anyOf("label", text("y")))
	r.finds("", "", anyOf("size", integer(7)))
	r.finds("", "", element("membership", memberIs("folder", text("inbox"))))
	r.finds("", "a", anyOf("kind", text("pdf")))
	// The tenant and the time are replaced too.
	d := doc("a", 9, nil, "third page")
	d.Tenant = "u"
	r.apply("s", put(d))
	if h := r.same(r.query("third", []string{"u"}, "s"), 0); len(h) != 1 || h[0].GetTimeMs() != 9 {
		r.errorf("after a move to another tenant: %s", brief(h))
	}
	if h := r.same(r.query("third", []string{"t"}, "s"), 0); len(h) != 0 {
		r.errorf("the tenant before still finds %s", brief(h))
	}
	r.apply("s", remove("a"))
	r.finds("", "")
	r.finds("third", "")
	r.apply("s", put(doc("a", 1, nil)))
	r.finds("", "a")
	r.finds("third", "")
}

func setReplaces(r *run) {
	r.apply("s", put(doc("a", 5, fields{"kind": texts("mail"), "size": ints(7), "label": texts("x", "y"), "membership": elements(members{"folder": text("inbox"), "seen": integer(0)})}, "some words")),
		put(doc("b", 4, fields{"kind": texts("mail"), "label": texts("x")}, "other words")))
	r.apply("s", set("a", fields{"label": texts("z"), "membership": elements(members{"folder": text("work"), "seen": integer(1)}, members{"folder": text("inbox"), "seen": integer(1)})}))
	r.finds("words", "a b")
	r.finds("some", "a", anyOf("label", text("z")), anyOf("kind", text("mail")), anyOf("size", integer(7)))
	r.finds("", "b", anyOf("label", text("x")))
	r.finds("", "a", element("membership", memberIs("folder", text("inbox")), memberIs("seen", integer(1))))
	r.finds("", "", element("membership", memberIs("seen", integer(0))))
	// An empty value clears a field.
	r.apply("s", set("a", fields{"label": {}, "size": {}, "membership": {}, "kind": texts("pdf")}))
	r.finds("", "b", anyOf("label", text("x"), text("y"), text("z")))
	r.finds("", "a b", none(between("size", integer(-100), nil)))
	r.finds("", "", element("membership", memberIn("seen", integer(-5), nil)))
	r.finds("some", "a", anyOf("kind", text("pdf")))
	// One that is not there stays absent and is named, once.
	a := r.apply("s", set("nobody", fields{"kind": texts("x"), "label": texts("x")}), set("b", fields{"kind": texts("y")}), set("no-one", fields{"kind": texts("x")}), set("nobody", fields{"size": ints(1)}))
	if got := fmt.Sprint(a.GetAbsentIds()); got != "[nobody no-one]" {
		r.errorf("the absent documents are %s", got)
	}
	r.finds("", "a b")
	r.finds("", "b", anyOf("label", text("x")))
}

func changesInOrder(r *run) {
	k := func(s string) fields { return fields{"kind": texts(s), "label": texts(s)} }
	kind := func(s string) *searchv1alpha1.Filter { return anyOf("kind", text(s)) }
	label := func(s string) *searchv1alpha1.Filter { return anyOf("label", text(s)) }
	a := r.apply("s",
		set("a", k("early")), // not there yet
		put(doc("a", 1, k("one"), "one")), set("a", k("two")), remove("a"),
		set("a", k("gone")), // gone again
		put(doc("a", 2, k("three"), "three")), set("a", fields{"kind": texts("four")}),
		put(doc("b", 1, k("b"), "bee")), remove("b"),
		put(doc("c", 3, k("c"), "first")), put(doc("c", 0, k("d"), "last")))
	if got := fmt.Sprint(a.GetAbsentIds()); got != "[a]" {
		r.errorf("the absent documents are %s", got)
	}
	r.finds("", "a c")
	r.finds("three", "a", kind("four"), label("three"))
	r.finds("one OR first OR bee", "")
	r.finds("last", "c", kind("d"))
	// The same over documents that were there before the request.
	a = r.apply("s", set("a", k("five")), remove("a"), set("a", k("gone")), remove("c"), put(doc("c", 7, nil, "again")), set("c", k("six")), remove("never"))
	if got := fmt.Sprint(a.GetAbsentIds()); got != "[a]" {
		r.errorf("the absent documents are %s", got)
	}
	r.finds("", "c")
	r.finds("again", "c", kind("six"), label("six"))
	// A set before a put of a document that was there, and before one that was not.
	a = r.apply("s", set("c", k("x")), put(doc("c", 7, nil, "anew")), set("e", k("x")), put(doc("e", 6, nil, "anew")))
	if got := fmt.Sprint(a.GetAbsentIds()); got != "[e]" {
		r.errorf("the absent documents are %s", got)
	}
	r.finds("anew", "c e", none(kind("x")), none(label("x")))
}

func badChanges(r *run) {
	r.apply("s", put(doc("a", 1, fields{"kind": texts("old")}, "alpha")))
	long := strings.Repeat("x", search.MaxName+1)
	tenant := func(name string) *searchv1alpha1.Change {
		d := doc("z", 1, nil)
		d.Tenant = name
		return put(d)
	}
	part := func(p *searchv1alpha1.Part) *searchv1alpha1.Change {
		return put(&searchv1alpha1.Document{Id: "z", Tenant: "t", Parts: []*searchv1alpha1.Part{p}})
	}
	const f = "changes.put.fields"
	for _, c := range []struct {
		what, path string
		change     *searchv1alpha1.Change
	}{
		{"no change", "changes", &searchv1alpha1.Change{}},
		{"no id", "changes.put.id", put(doc("", 1, nil))},
		{"a long id", "changes.put.id", put(doc(long, 1, nil))},
		{"an id with a NUL", "changes.put.id", put(doc("a\x00b", 1, nil))},
		{"no tenant", "changes.put.tenant", tenant("")},
		{"the tenant *", "changes.put.tenant", tenant("*")},
		{"a tenant with a line break", "changes.put.tenant", tenant("a\nb")},
		{"a long part name", "changes.put.parts.name", part(&searchv1alpha1.Part{Name: long})},
		{"a language that is no tag", "changes.put.parts.language", part(&searchv1alpha1.Part{Language: "Dutch!"})},
		{"a field that is not declared", f, put(doc("z", 1, fields{"colour": texts("red")}))},
		{"a text in an int field", f, put(doc("z", 1, fields{"size": texts("7")}))},
		{"an int in a text field", f, put(doc("z", 1, fields{"kind": ints(7)}))},
		{"two values in a field of one", f, put(doc("z", 1, fields{"kind": texts("a", "b")}))},
		{"a value of no kind", f, put(doc("z", 1, fields{"kind": {Values: []*searchv1alpha1.Value{{}}}}))},
		{"a text with a NUL", f, put(doc("z", 1, fields{"kind": texts("a\x00")}))},
		{"a long text", f, put(doc("z", 1, fields{"kind": texts(strings.Repeat("x", search.MaxText+1))}))},
		{"elements in a text field", f, put(doc("z", 1, fields{"kind": elements(members{"folder": text("x")})}))},
		{"values in a group", f, put(doc("z", 1, fields{"membership": texts("x")}))},
		{"a member that is not declared", f, put(doc("z", 1, fields{"membership": elements(members{"colour": text("x")})}))},
		{"a member of another type", f, put(doc("z", 1, fields{"membership": elements(members{"seen": text("x")})}))},
		{"an element with nothing in it", f, put(doc("z", 1, fields{"membership": elements(members{})}))},
		{"a set without an id", "changes.set.id", set("", fields{"kind": texts("x")})},
		{"a set of nothing", "changes.set.fields", set("a", nil)},
		{"a set of a field that is not declared", "changes.set.fields", set("a", fields{"colour": texts("x")})},
		{"a removal without an id", "changes.remove_id", remove("")},
	} {
		_, err := r.c.Write.Apply(r.ctx, connect.NewRequest(&searchv1alpha1.ApplyRequest{Scope: r.scope("s"), ExpectRevision: 1,
			Changes: []*searchv1alpha1.Change{set("a", fields{"kind": texts("new")}), put(doc("before", 1, nil, "beta")), c.change}}))
		r.refused(c.what, err, connect.CodeInvalidArgument, search.ReasonArgument, c.path)
	}
	refuse := func(what, path string, req *searchv1alpha1.ApplyRequest) {
		_, err := r.c.Write.Apply(r.ctx, connect.NewRequest(req))
		r.refused(what, err, connect.CodeInvalidArgument, search.ReasonArgument, path)
	}
	refuse("no scope", "scope", &searchv1alpha1.ApplyRequest{Changes: []*searchv1alpha1.Change{remove("a")}})
	refuse("a long state", "next_state", &searchv1alpha1.ApplyRequest{Scope: r.scope("s"), ExpectRevision: 1, NextState: make([]byte, search.MaxState+1)})
	many := make([]*searchv1alpha1.Change, search.MaxChanges+1)
	for i := range many {
		many[i] = remove("a")
	}
	refuse("1001 changes", "changes", &searchv1alpha1.ApplyRequest{Scope: r.scope("s"), ExpectRevision: 1, Changes: many})
	r.finds("", "a", anyOf("kind", text("old")))
	r.finds("beta", "")
	if c := r.cursor("s"); c.GetRevision() != 1 {
		r.errorf("a refused Apply moved the cursor to %d", c.GetRevision())
	}
	// The largest of what is allowed.
	big := strings.Repeat("é", search.MaxText/2)
	r.apply("s", put(&searchv1alpha1.Document{Id: strings.Repeat("i", search.MaxName), Tenant: strings.Repeat("t", search.MaxName), TimeMs: -1 << 63,
		Fields: fields{"kind": texts(big), "label": texts(big, big), "size": ints(1<<63 - 1), "number": ints(-1<<63, 0, 1<<63-1)},
		Parts:  []*searchv1alpha1.Part{{Name: strings.Repeat("p", search.MaxPartName), Position: -1 << 63, Text: "largest"}}}))
	r.finds("largest", strings.Repeat("i", search.MaxName), anyOf("label", text(big)), anyOf("size", integer(1<<63-1)), anyOf("number", integer(-1<<63)))
}

func wholeApply(r *run) {
	const docs = 40
	state := func(kind string) (cs []*searchv1alpha1.Change) {
		for i := range docs {
			cs = append(cs, put(doc(fmt.Sprint("d", i), int64(i), fields{"kind": texts(kind)}, "same "+kind)))
		}
		return cs
	}
	r.apply("s", state("red")...)
	done := make(chan struct{})
	var wg sync.WaitGroup
	reads := 0
	wg.Go(func() {
		q := &searchv1alpha1.FacetsRequest{Query: r.query("same", []string{"*"}, "s"), Fields: []*searchv1alpha1.FacetField{{Field: "kind"}}}
		for {
			f, err := r.c.Read.Facets(r.ctx, connect.NewRequest(q))
			if err != nil {
				r.errorf("a read beside a writer: %w", err)
				return
			}
			if v := f.Msg.GetFacets()[0].GetValues(); f.Msg.GetDocuments() != docs || len(v) != 1 || v[0].GetDocuments() != docs {
				r.errorf("a read beside a writer saw a part of an Apply: %v", f.Msg)
				return
			}
			reads++
			select {
			case <-done:
				return
			default:
			}
		}
	})
	defer wg.Wait()
	defer close(done)
	for i := range 12 {
		if i == 4 { // an Erase beside them changes nothing; a driver without one refuses it
			wg.Go(func() {
				if _, err := r.c.Write.Erase(r.ctx, connect.NewRequest(&searchv1alpha1.EraseRequest{})); err != nil && connect.CodeOf(err) != connect.CodeUnimplemented {
					r.errorf("an Erase beside reads and writes: %w", err)
				}
			})
		}
		r.apply("s", state([]string{"blue", "red"}[i%2])...)
	}
}

func grantIsMandatory(r *run) {
	r.apply("s", put(doc("a", 1, fields{"kind": texts("x")}, "alpha")))
	s := r.scope("s")
	many := make([]string, search.MaxGrant+1)
	for i := range many {
		many[i] = fmt.Sprint("n", i)
	}
	for _, c := range []struct {
		what, path string
		q          *searchv1alpha1.Query
	}{
		{"no query", "query.scopes", nil},
		{"no scope", "query.scopes", &searchv1alpha1.Query{Tenants: []string{"t"}}},
		{"an empty scope", "query.scopes", &searchv1alpha1.Query{Scopes: []string{s, ""}, Tenants: []string{"t"}}},
		{"101 scopes", "query.scopes", &searchv1alpha1.Query{Scopes: many, Tenants: []string{"t"}}},
		{"no tenant", "query.tenants", &searchv1alpha1.Query{Scopes: []string{s}}},
		{"an empty tenant", "query.tenants", &searchv1alpha1.Query{Scopes: []string{s}, Tenants: []string{""}}},
		{"* beside a tenant", "query.tenants", &searchv1alpha1.Query{Scopes: []string{s}, Tenants: []string{"t", "*"}}},
		{"* twice", "query.tenants", &searchv1alpha1.Query{Scopes: []string{s}, Tenants: []string{"*", "*"}}},
		{"101 tenants", "query.tenants", &searchv1alpha1.Query{Scopes: []string{s}, Tenants: many}},
	} {
		_, err := r.c.Read.Search(r.ctx, connect.NewRequest(&searchv1alpha1.SearchRequest{Query: c.q}))
		r.refused("Search with "+c.what, err, connect.CodeInvalidArgument, search.ReasonArgument, c.path)
		_, err = r.c.Read.Facets(r.ctx, connect.NewRequest(&searchv1alpha1.FacetsRequest{Query: c.q, Fields: []*searchv1alpha1.FacetField{{Field: "kind"}}}))
		r.refused("Facets with "+c.what, err, connect.CodeInvalidArgument, search.ReasonArgument, c.path)
	}
	// * is no scope, and no pattern.
	r.findsQuery(&searchv1alpha1.Query{Scopes: []string{"*"}, Tenants: []string{"*"}, Text: "alpha"}, "")
	r.findsQuery(&searchv1alpha1.Query{Scopes: []string{r.prefix + "%"}, Tenants: []string{"*"}, Text: "alpha"}, "")
	r.findsQuery(r.query("alpha", []string{"t%"}, "s"), "")
	r.findsQuery(r.query("alpha", []string{"T"}, "s"), "")
	r.findsQuery(r.query("alpha", many[:search.MaxGrant], "s"), "")
}

func grantHolds(r *run) {
	of := func(tenant, id, word string, time int64) *searchv1alpha1.Change {
		d := doc(id, time, fields{"kind": texts(tenant), "label": texts(tenant, "all"), "number": ints(time), "membership": elements(members{"folder": text(tenant), "seen": integer(time)})}, "shared "+word, "secret of "+word)
		d.Tenant = tenant
		return put(d)
	}
	r.apply("s", of("ann", "a1", "ann", 1), of("bob", "b1", "bob", 2), of("ann", "a2", "ann", 3), of("bob", "b2", "bob", 4), of("cy", "c1", "cy", 5))
	r.apply("s2", of("ann", "a1", "ann", 6), of("bob", "a2", "bob", 7))
	all := []*searchv1alpha1.FacetField{{Field: "kind"}, {Field: "label"}, {Field: "number"}, {Field: "membership", Member: "folder"}, {Field: "membership", Member: "seen"}}
	for _, wanted := range []string{"", "shared", "secret", `"secret of"`, "shar*", "bob OR ann", "shared -bob", "bob", "shared -ann"} {
		for _, filter := range []*searchv1alpha1.Filter{nil, anyOf("label", text("all")), anyOf("kind", text("bob")), none(anyOf("kind", text("bob"))), element("membership", memberIs("folder", text("bob"))),
			none(element("membership", memberIs("folder", text("bob"))))} {
			for _, tenants := range [][]string{{"ann"}, {"bob"}, {"ann", "cy"}, {"nobody"}, {"*"}} {
				for _, scopes := range [][]string{{"s"}, {"s2"}, {"s", "s2"}, {"none"}} {
					q := r.query(wanted, tenants, scopes...)
					if filter != nil {
						q.Filters = append(q.Filters, filter)
					}
					for _, h := range r.same(q, 1) {
						if tenants[0] != "*" && !slices.Contains(tenants, h.GetTenant()) || !slices.ContainsFunc(scopes, func(s string) bool { return r.scope(s) == h.GetScope() }) {
							r.errorf("LEAK: a query of %v over %v tells of %v", tenants, scopes, h)
						}
					}
					f := r.sameFacets(&searchv1alpha1.FacetsRequest{Query: q, Fields: all})
					for _, x := range f.GetFacets() {
						if n := x.GetField().GetField(); n != "kind" && x.GetField().GetMember() != "folder" {
							continue
						}
						for _, v := range x.GetValues() {
							if tenants[0] != "*" && !slices.Contains(tenants, v.GetValue().GetText()) {
								r.errorf("LEAK: a count of %v over %v tells of %v", tenants, scopes, v)
							}
						}
					}
				}
			}
		}
	}
	// The last page of a tenant is the last, whatever others have after it.
	p, err := r.c.Read.Search(r.ctx, connect.NewRequest(&searchv1alpha1.SearchRequest{Query: r.query("shared", []string{"ann"}, "s"), PageSize: 2}))
	r.must("Search", err)
	if len(p.Msg.GetHits()) != 2 || len(p.Msg.GetNextPageToken()) != 0 {
		r.errorf("a page of all that ann has: %d hits, and a token of %d bytes", len(p.Msg.GetHits()), len(p.Msg.GetNextPageToken()))
	}
	// A token does not carry the grant it was made under.
	p, err = r.c.Read.Search(r.ctx, connect.NewRequest(&searchv1alpha1.SearchRequest{Query: r.query("shared", []string{"*"}, "s"), PageSize: 1}))
	r.must("Search", err)
	_, err = r.c.Read.Search(r.ctx, connect.NewRequest(&searchv1alpha1.SearchRequest{Query: r.query("shared", []string{"ann"}, "s"), PageSize: 1, PageToken: p.Msg.GetNextPageToken()}))
	r.refused("the token of another grant", err, connect.CodeInvalidArgument, search.ReasonArgument, "page_token")
	// A write to one scope does not reach the document with the same id in another.
	r.apply("s2", remove("a1"), set("a2", fields{"kind": texts("moved")}))
	r.findsQuery(r.query("shared", []string{"ann"}, "s", "s2"), "a2 a1")
	r.findsQuery(r.query("shared", []string{"*"}, "s2"), "a2")
}

func wordsFolded(r *run) {
	r.apply("s", put(doc("a", 3, nil, "Das Straßenfest in ŁÓDŹ; ΟΔΟΣ οδός, İzmir, Æsir")),
		put(doc("b", 2, nil, "Ёлка и Йод: МОЙ дом")),
		put(doc("c", 1, nil, "№7 x² ﬁn e\u0301te\u0301 O'Neil a_b@x.org 1.5e3 "+strings.Repeat("Q", 3000)+" nul\x00end")))
	for q, want := range map[string]string{
		"strassenfest": "a", "STRASSENFEST": "a", "Straßenfest": "a", "lodz": "a", "Łódź": "a", "οδος": "a", "ΟΔΌΣ": "a", "izmir": "a", "aesir": "a",
		"елка": "b", "ЁЛКА": "b", "йод": "b", "иод": "", "мой": "b", `"мои"`: "",
		"7": "c", "no7": "", "x": "c", "x2": "", "fin": "c", "été": "c", "ete": "c", `"o neil"`: "c", "o'neil": "c", "a_b@x.org": "c", `"1 5e3"`: "c",
		strings.Repeat("q", 1000): "c", `"nul end"`: "c",
	} {
		r.finds(q, want)
	}
}

func phrases(r *run) {
	r.apply("s", put(doc("a", 3, nil, "The invoice is paid, not the contracts", "blue whale")),
		put(doc("b", 2, nil, "invoices paid: the contract")),
		put(doc("c", 1, nil, "paid invoice", "whale", "blue")))
	for q, want := range map[string]string{
		`"invoice is paid"`: "a", `"invoice paid"`: "", `"invoices paid"`: "b", `"paid invoice"`: "c", `"INVOICES, paid!"`: "b",
		`"contract"`: "b", `"contracts"`: "a", `"blue whale"`: "a", `"whale blue"`: "", `"the contract`: "b", // no second quote
		`"invoice" "paid"`: "a c", `"blue"whale`: "a", `"paid the"`: "b", `""`: "", `"" whale`: "a c", `"invoice* paid"`: "", `"invoices* paid"`: "b",
		`whale"blue`: "a", // a quote inside a word is a separator
	} {
		if q == `""` {
			_, err := r.c.Read.Search(r.ctx, connect.NewRequest(&searchv1alpha1.SearchRequest{Query: r.query(q, []string{"*"}, "s")}))
			r.refused("an empty phrase", err, connect.CodeInvalidArgument, search.ReasonArgument, "query.text")
			continue
		}
		r.finds(q, want)
	}
}

func beginnings(r *run) {
	r.apply("s", put(doc("a", 6, nil, "Подписали договорённости вчера")), put(doc("b", 5, nil, "My résumés, and the contractor")),
		put(doc("c", 4, nil, "huurcontract, foo-barbecue")), put(doc("d", 3, nil, "coffee and 20261224")), put(doc("e", 2, nil, "the co foo bar")),
		put(doc("f", 1, nil, "she ran while running")))
	for q, want := range map[string]string{
		"договор*": "a", "ДОГОВ*": "a", "договорен*": "a", "говор*": "", "resum*": "b", "RÉSUM*": "b", "contract*": "b", "(contract*),": "", "contract**": "b",
		"huur*": "c", "ract*": "", "2026*": "d", "cof*": "d", "foo-bar*": "c e", "foo*bar": "e", "foo*barb": "",
		"runn*": "f", "rann*": "", "the* contract*": "b", "contract* -resum*": "", "and -contract*": "d", "contract* OR cof*": "b d", `"contract*"`: "", "contractor* and": "b",
		// a word of several parts keeps its star where it is one thing: after a minus and beside OR
		"foo -foo-barb*": "e", "foo -foo-bar*": "", "foo -foo-bax*": "c e", "foo-barb* OR cof*": "c d", "cof* OR foo-barb*": "c d",
	} {
		r.finds(q, want)
	}
	for _, q := range []string{"co*", "c*", "coffee -co*", "coffee OR co*", "foo-ba*", "до*"} { // fewer than 3 letters
		_, err := r.c.Read.Search(r.ctx, connect.NewRequest(&searchv1alpha1.SearchRequest{Query: r.query(q, []string{"*"}, "s")}))
		r.refused(fmt.Sprintf("Search for %q", q), err, connect.CodeInvalidArgument, search.ReasonArgument, "query.text")
	}
}

func ors(r *run) {
	r.apply("s", put(doc("a", 4, nil, "red fish")), put(doc("b", 3, nil, "blue fish")), put(doc("c", 2, nil, "green e mail")), put(doc("d", 1, nil, "e or f")))
	for q, want := range map[string]string{
		"red OR blue": "a b", "red OR blue fish": "a b", "fish red OR green": "a", "red OR blue OR green": "a b c", "red or blue": "", "or": "d", "OR": "d", "OR red": "", "OR f": "d", "red OR": "a",
		"red OR OR blue": "a b", "red OR ! blue": "a b", `"red fish" OR gre*`: "a c", "red OR e-mail": "a c", "red OR mail-e": "a", "mail-e": "c", "red OR -blue": "a", "fish -red OR blue": "b", "red -green OR fish": "a b",
		`"OR"`: "d", "e -OR": "c",
		// before OR too, a word of several parts is one thing
		"e-mail OR red": "a c", "mail-e OR red": "a", "fish e-mail OR red": "a", "blue OR e-mail OR red": "a b c", "e-mail -blue OR red": "a c", "e-mail ! OR red": "a c",
		"red e-mail OR blue": "", "e-mail OR": "c", "e-mail OR -blue": "c",
	} {
		r.finds(q, want)
	}
}

func onePlace(r *run) {
	d := doc("a", 2, nil, "hola", "la reunion", "hola otra reunion")
	d.Parts[1].Name, d.Parts[1].Position = "second", 221
	r.apply("s", put(d), put(doc("b", 1, nil, "hola", "reunion")), put(doc("c", 0, nil, " .,!? ", "", "\n")))
	r.finds("hola reunion", "a")
	r.finds("hola", "a b")
	h := r.same(r.query("reunion", []string{"*"}, "s"), 0)
	if len(h) != 2 || h[0].GetPlaces() != 2 || h[0].GetFirst().GetName() != "second" || h[0].GetFirst().GetPosition() != 221 || h[1].GetPlaces() != 1 {
		r.errorf("places of reunion: %s", brief(h))
	}
	h = r.same(r.query("", []string{"*"}, "s"), 0)
	if len(h) != 3 || h[0].GetFirst() != nil || h[0].GetPlaces() != 0 {
		r.errorf("a query without words tells of places: %s", brief(h))
	}
}

func minus(r *run) {
	long := "alpha " + strings.Repeat("filler many words ", 1500) + " omega"
	r.apply("s", put(doc("a", 5, nil, "house for sale", "nothing here")), put(doc("b", 4, nil, "house", "sale")), put(doc("c", 3, nil, "house alone")),
		put(doc("d", 2, nil, long)), put(doc("e", 1, nil, "house with contracts")))
	r.finds("house -sale", "c e")
	r.finds("house -nothing", "b c e")
	r.finds("alpha -omega", "") // on the two sides of a cut
	r.finds("alpha -sale", "d")
	r.finds("house -contract", "a b c")
	r.finds(`house -"contract"`, "a b c e")
	r.finds(`house -"for sale"`, "b c e")
	r.finds("house -cont*", "a b c")
	r.finds("house -sale -alone", "e")
	r.finds("house - sale", "a")
	r.finds("house --sale", "c e")
	r.finds("-sale house", "c e")
	r.finds("house -house", "")
	r.finds("house -for-sale", "b c e") // the parts of one word, in a row
	r.finds("house -sale-for", "a b c e")
	r.finds("house sale-for", "a")
	// What a minus hides is what the same thing finds.
	for _, x := range []string{"sale", `"for sale"`, "cont*", "nothing", "contract"} {
		found, hidden := r.same(r.query(x, []string{"*"}, "s"), 0), r.same(r.query("house -"+x, []string{"*"}, "s"), 0)
		for _, h := range hidden {
			if slices.ContainsFunc(found, func(f *searchv1alpha1.Hit) bool { return f.GetId() == h.GetId() }) {
				r.errorf("%s finds %s and -%s does not hide it", x, h.GetId(), x)
			}
		}
	}
}

func nothingToLookFor(r *run) {
	r.apply("s", put(doc("a", 1, nil, "alpha")))
	r.finds("", "a")
	r.finds(" \t\n\u00a0\u2003", "a")
	for _, q := range []string{"-alpha", "-other", "???", "*", "-", `"`, `" , "`, "-a -b", "\x00", "😀"} {
		_, err := r.c.Read.Search(r.ctx, connect.NewRequest(&searchv1alpha1.SearchRequest{Query: r.query(q, []string{"*"}, "s")}))
		r.refused(fmt.Sprintf("Search for %q", q), err, connect.CodeInvalidArgument, search.ReasonArgument, "query.text")
		_, err = r.c.Read.Facets(r.ctx, connect.NewRequest(&searchv1alpha1.FacetsRequest{Query: r.query(q, []string{"*"}, "s")}))
		r.refused(fmt.Sprintf("Facets for %q", q), err, connect.CodeInvalidArgument, search.ReasonArgument, "query.text")
	}
	word := strings.Repeat("a ", search.MaxQueryWords)
	r.finds(word, "")
	for what, q := range map[string]string{"65 words": word + "a", "65 words of a phrase": `"` + word + `a"`, "65 words to hide": "alpha -" + strings.Repeat("a-", search.MaxQueryWords), "1025 bytes": strings.Repeat("a", search.MaxQueryText+1)} {
		_, err := r.c.Read.Search(r.ctx, connect.NewRequest(&searchv1alpha1.SearchRequest{Query: r.query(q, []string{"*"}, "s")}))
		r.refused(what, err, connect.CodeInvalidArgument, search.ReasonArgument, "query.text")
	}
}

// hostile are texts with signs that a database's own query language, or SQL, would read.
var hostile = []string{
	`alpha" OR "beta`, `alpha") OR (exact : "beta`, `exact:alpha`, `forms : alpha`, `{exact forms} : alpha`, `NEAR(alpha beta)`, `NEAR(alpha beta, 5)`, `alpha AND beta`, `alpha NOT beta`,
	`alpha + beta`, `^alpha`, `alpha:*`, `alpha:A`, `'alpha':*A`, `alpha & beta`, `alpha | beta`, `!alpha`, `alpha & !beta`, `alpha <-> beta`, `alpha <2> beta`, `(alpha`, `alpha)`, `((((alpha))))`,
	`alpha\`, `\'alpha`, `alpha'; drop table doc; --`, `' OR ''='`, `alpha' OR 1=1 --`, `alpha /* beta */`, `$1 alpha`, `? alpha`, `:alpha @beta`, `alpha% _lpha`, "alpha\x00beta", "alpha\tbeta\r\n", `"alpha''beta"`,
	`"alpha ' beta"`, `alpha"beta"`, `rank:alpha`, `en:alpha`, `alpha\u0000`, "alpha\ufeffbeta", "\u202ealpha", `alpha*beta*`, `*alpha`, `al*ha`,
}

func signs(r *run) {
	r.apply("s", put(doc("a", 4, nil, "alpha beta")), put(doc("b", 3, nil, "beta")), put(doc("c", 2, nil, `alpha'); delete from doc; -- "beta" \' $1 ? :x`)),
		put(doc("d", 1, nil, "exact alpha forms 1 and not near rank en u0000 beta or a lpha drop table doc")))
	for _, q := range hostile {
		r.same(r.query(q, []string{"*"}, "s"), 0)
		r.same(r.query("beta -"+q, []string{"*"}, "s"), 0)
		r.same(r.query(`"`+q+`" OR beta`, []string{"*"}, "s"), 0)
	}
	// And names, values and ids are values.
	var cs []*searchv1alpha1.Change
	for i, s := range hostile {
		if strings.ContainsAny(s, "\x00\t\r\n") || strings.Contains(s, "\ufeff") {
			continue
		}
		d := doc(s, int64(100+i), fields{"kind": texts(s), "label": texts(s, "x"), "membership": elements(members{"folder": text(s)})}, s)
		d.Tenant = s
		cs = append(cs, put(d))
	}
	r.apply(`it's "s"; --`, cs...)
	for _, c := range cs {
		s := c.GetPut().GetId()
		q := r.query("", []string{s}, `it's "s"; --`)
		r.findsQuery(q, s)
		q = r.query("", []string{"*"}, `it's "s"; --`)
		q.Filters = []*searchv1alpha1.Filter{anyOf("kind", text(s)), anyOf("label", text(s)), element("membership", memberIs("folder", text(s)))}
		r.findsQuery(q, s)
	}
	r.sameFacets(&searchv1alpha1.FacetsRequest{Query: r.query("", []string{"*"}, `it's "s"; --`), Limit: 100,
		Fields: []*searchv1alpha1.FacetField{{Field: "kind"}, {Field: "label"}, {Field: "membership", Member: "folder"}}})
}

func cuts(r *run) {
	filler := func(from, n int) string {
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, "f%d ", from+i)
		}
		return b.String()
	}
	wide := func(n int) string { // different words of about 390 bytes
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, "%s%05d ", strings.Repeat("w", 385), i)
		}
		return b.String()
	}
	r.apply("s",
		put(doc("words", 9, nil, "start "+filler(0, words.MaxWords-2)+"last over the cut")), // "last" is word 4000
		put(doc("fits", 8, nil, "begin "+filler(0, words.MaxWords-2)+"finish")),
		put(doc("repeats", 7, nil, "head "+strings.Repeat("cell ", words.MaxRepeat)+"cell tail")),
		put(doc("equal", 6, nil, "front "+strings.Repeat("Cell cell ", words.MaxRepeat/2)+"cell back")),
		put(doc("bytes", 5, nil, "wideone "+wide(3000)+"widetwo")),
		put(doc("one", 4, nil, strings.Repeat("z", 200_000)+" zebra")))
	r.finds(`"last"`, "words")
	r.finds(`"over the cut"`, "words")
	r.finds(`"last over"`, "") // a phrase does not run over a cut
	r.finds("start last", "words")
	r.finds("start over", "words") // words of two pieces of one text do meet
	r.finds(`"start f0" over`, "words")
	r.finds(`"last over" start`, "")
	r.finds("start -over", "")
	r.finds("begin finish", "fits")
	r.finds("head cell", "repeats")
	r.finds("tail cell", "repeats")
	r.finds("head tail", "repeats")
	r.finds(`"cell cell"`, "repeats equal")
	r.finds("front back", "equal")
	r.finds("wideone", "bytes")
	r.finds("widetwo", "bytes")
	r.finds("wideone widetwo", "bytes")
	r.finds("zebra", "one")
	h := r.same(r.query("cell", []string{"*"}, "s"), 0)
	if len(h) != 2 || h[0].GetPlaces() != 2 || h[1].GetPlaces() != 1 {
		r.errorf("places of a part that is cut: %s", brief(h))
	}
	r.apply("s", put(doc("words", 9, nil, "short")))
	r.finds("start OR over", "")
	// More places than a document may have.
	many := &searchv1alpha1.Document{Id: "many", Tenant: "t"}
	for range search.MaxPlaces + 1 {
		many.Parts = append(many.Parts, &searchv1alpha1.Part{Text: "a"})
	}
	_, err := r.c.Write.Apply(r.ctx, connect.NewRequest(&searchv1alpha1.ApplyRequest{Scope: r.scope("s"), ExpectRevision: r.revision["s"], Changes: []*searchv1alpha1.Change{put(many)}}))
	r.refused("65,537 parts", err, connect.CodeInvalidArgument, search.ReasonArgument, "changes.put.parts")
}

// manyTimes holds what a database that keeps few positions of a word gets wrong: phrases and counts far into a text.
func manyTimes(r *run) {
	var b strings.Builder
	for i := range 1200 {
		fmt.Fprintf(&b, "cell n%d ", i)
	}
	b.WriteString("the closing cell balance is nineteen")
	r.apply("s", put(doc("a", 2, fields{"kind": texts("x")}, b.String())), put(doc("b", 1, fields{"kind": texts("x")}, "cell balance, closing the cell")))
	for q, want := range map[string]string{
		`"closing cell balance"`: "a", `"cell balance"`: "a b", `"cell balance is nineteen"`: "a", `"balance cell"`: "", `"closing balance"`: "", `"cell n1199"`: "a", `"n1198 cell n1199 the"`: "a", `"cell n1198 n1199"`: "",
		`"n700 cell n701"`: "a", "cell": "a b", "cells": "a b", "cell nineteen": "a", "nineteen -cell": "", `cell -"closing cell"`: "b", `cell -"cell closing"`: "a b",
	} {
		r.finds(q, want)
	}
	f := r.sameFacets(&searchv1alpha1.FacetsRequest{Query: r.query("cell", []string{"*"}, "s"), Fields: []*searchv1alpha1.FacetField{{Field: "kind"}}})
	if f.GetDocuments() != 2 || len(f.GetFacets()) != 1 || len(f.GetFacets()[0].GetValues()) != 1 || f.GetFacets()[0].GetValues()[0].GetDocuments() != 2 {
		r.errorf("the counts of a word that is there 1,201 times: %v", f)
	}
}

func exactParts(r *run) {
	mail := func(id string, time int64, from, text string) *searchv1alpha1.Change {
		d := doc(id, time, nil, from, text)
		d.Parts[0].Name, d.Parts[1].Name = "from", "text"
		d.Parts[0].Language, d.Parts[1].Language = "en", "en"
		return put(d)
	}
	r.apply("s", mail("a", 3, "Carl Contract <carl@example.org>", "two invoices"), mail("b", 2, "Zoë Müller", "the contracts of Carl"), mail("c", 1, "Contracts Department", "nothing"))
	for q, want := range map[string]string{
		"carl": "a b", "carls": "b", "CARL": "a b", "carl*": "a b", `"carl contract"`: "a", `"contract carl"`: "a", "contract": "a b", "contracts": "b c", "contract*": "a b c", "zoe": "b", "muller": "b",
		"mullers": "", "invoice": "a", "invoice -carls": "a", "invoice -carl": "", "nothing -contract": "c", "nothing -contracts": "", `"müller the"`: "", "department OR carls": "b c",
	} {
		r.finds(q, want)
	}
	for part, want := range map[string]int{"from": 1, "text": 2, "": 2} {
		if got := r.sameMark(&searchv1alpha1.MarkRequest{Query: "contract", Text: "contracts, contract", Language: "en", Part: part}); len(got) != want {
			r.errorf("Mark in the part %q: %v, want %d", part, got, want)
		}
	}
}

// post is a mail of the tenant "t": each name and each address in a part of its own, then the texts.
func post(id string, time int64, from, to []string, texts ...string) *searchv1alpha1.Change {
	d := &searchv1alpha1.Document{Id: id, Tenant: "t", TimeMs: time}
	add := func(name string, all []string) {
		for _, s := range all {
			d.Parts = append(d.Parts, &searchv1alpha1.Part{Name: name, Position: int64(len(d.Parts)), Text: s})
		}
	}
	add("from", from)
	add("to", to)
	add("page", texts)
	return put(d)
}

type names = []string

func namesAndTexts(r *run) {
	r.apply("s",
		post("from", 1, names{"Nora Kern", "nora@acme.example"}, names{"Bo Lind", "bo@home.example"}, "invoice"),
		post("to", 2, names{"info@home.example"}, names{"Nora Kern", "nora@acme.example"}, "report"),
		post("bill", 3, names{"Bo Lind", "bo@acme.example"}, names{"Zoë-May de Wit", "zoe@home.example"}, "invoice of May", "invoice_7.pdf", "total amount"),
		post("empty", 4, names{"Cas Kern"}, names{""}, ""),
		post("chat", 5, nil, nil, "invoice"),
		post("ru", 6, names{"Игорь Сомов", "igor@post.example"}, names{"Вера Орлова", "nora@post.example"}, "Счёт за май"),
		post("nl", 7, names{"Tom de Wit", "tom@bedrijf.example"}, names{"Lotte Visser", "lotte@bedrijf.example"}, "De factuur van mei"))
	for q, want := range map[string]string{
		"nora":                            "ru to from", // the Russian one by an address
		"nora invoice":                    "from",
		"invoice -nora":                   "chat bill",
		"invoice -zoe":                    "chat from",
		"total bo":                        "bill",
		"total -bo":                       "",
		"total invoice":                   "", // two texts do not meet
		"total invoice bo":                "",
		"acme":                            "bill to from",
		"nora@acme.example":               "to from",
		"kern -nora@acme.example":         "empty",
		"nor*":                            "ru to from",
		"invoice -nor*":                   "chat bill",
		"nor* invoice":                    "from",
		"zoe":                             "bill",
		"bo zoe":                          "bill",
		"cas kern":                        "empty",
		`"Nora Kern"`:                     "to from",
		`"Nora Kern" invoice`:             "from",
		`"kern invoice"`:                  "", // out of a name, into the text
		`"kern nora"`:                     "", // into the address
		`"lind zoe"`:                      "", // into another name
		`"example invoice"`:               "",
		`invoice -"Nora Kern"`:            "chat bill",
		`"de wit"`:                        "nl bill",
		`"de wit" invoice`:                "bill",
		`"invoice of" bo "de wit"`:        "bill",
		"cas":                             "empty",
		"cass":                            "", // a name has no other forms
		"invoices nora":                   "from",
		"Сомов счет":                      "ru",
		"орлова":                          "ru",
		"счет -орлова":                    "",
		`"вера орлова"`:                   "ru",
		`"орлова счет"`:                   "",
		"factuur lotte":                   "nl",
		"factuur -tom":                    "",
		`"tom de wit"`:                    "nl",
		`"wit de factuur"`:                "",
		`"de factuur" lotte`:              "nl",
		`"nora kern" OR lotte invoice`:    "from",
		`"kern invoice" OR total bo`:      "bill",
		`"kern invoice" OR zebra invoice`: "",
	} {
		r.finds(q, want)
	}
}

func placesOfAHit(r *run) {
	r.apply("s", post("a", 2, names{"Nora Kern"}, names{"Bo Lind"}, "the invoice", "paid in May", "another invoice"), post("b", 1, names{"Nora Kern"}, names{"Bo Lind"}))
	// The place is the first that holds something of the query itself, and the count is of such places: the names are one.
	for q, want := range map[string]struct {
		name     string
		position int64
		places   int64
	}{
		"invoice":            {"page", 2, 2},
		"invoice nora":       {"page", 2, 2},
		"nora":               {"from", 0, 1},
		"nora bo":            {"from", 0, 1},
		"paid bo":            {"page", 3, 1},
		`"nora kern" may`:    {"page", 3, 1},
		"nora OR invoice":    {"from", 0, 3},
		"invoice OR may bo":  {"page", 2, 3},
		"invoice OR nora bo": {"from", 0, 3},
	} {
		h := r.same(r.query(q, []string{"*"}, "s"), 0)
		if len(h) == 0 || h[0].GetId() != "a" || h[0].GetFirst().GetName() != want.name || h[0].GetFirst().GetPosition() != want.position || h[0].GetPlaces() != want.places {
			r.errorf("%s: %s, want %s:%d x%d", q, brief(h), want.name, want.position, want.places)
		}
	}
	r.finds("nora bo", "a b")
	r.finds("invoice paid", "")
	r.finds("invoice may nora", "")
}

func longTexts(r *run) {
	// Pieces that are cut by the repeats of one word are short.
	fill := strings.Repeat("filler ", words.MaxRepeat)
	r.apply("s", put(doc("a", 1, nil, "opening words "+fill+"in the middle "+fill+"closing words", "another page")))
	for q, want := range map[string]string{
		"opening closing":               "a",
		"opening middle closing":        "a",
		`"opening words" closing`:       "a",
		`"closing words" opening`:       "a",
		`"opening words" "the middle"`:  "a",
		`"words opening" closing`:       "",
		`"closing opening"`:             "",
		"open* clos*":                   "a",
		"opening -closing":              "",
		"opening another":               "", // another part is another text
		`"opening words" OR zebra page`: "",
	} {
		r.finds(q, want)
	}
	h := r.same(r.query("opening closing", []string{"*"}, "s"), 0)
	if len(h) != 1 || h[0].GetPlaces() != 2 || h[0].GetPartlySearchable() {
		r.errorf("two words on two sides of two cuts: %s", brief(h))
	}
}

// budgets holds a driver to the words it keeps beside a place under the kit's declaration: 40 of the names and 120 of the other pieces.
func budgets(r *run) {
	numbered := func(prefix string, from, to int) string {
		var b strings.Builder
		for i := from; i < to; i++ {
			fmt.Fprintf(&b, "%s%d ", prefix, i)
		}
		return b.String()
	}
	a := r.apply("s",
		post("names", 3, names{numbered("n", 0, 30)}, names{numbered("n", 30, 50)}, "invoice"),
		post("text", 2, nil, nil, numbered("w", 0, words.MaxWords+300)),
		post("short", 1, names{"Nora"}, nil, "invoice"))
	if got := fmt.Sprint(a.GetPartlySearchableIds()); got != "[names text]" {
		r.errorf("the partly searchable documents are %s", got)
	}
	r.finds("invoice n0", "names")
	r.finds("invoice n39", "names")
	r.finds("invoice n40", "") // the last names are left out first
	r.finds("n40", "names")
	r.finds("n0 n49", "names")
	r.finds("w0 w4000", "text")
	r.finds("w3999 w4119", "text")
	r.finds("w3999 w4120", "")
	for _, h := range r.same(r.query("", []string{"*"}, "s"), 0) {
		if h.GetPartlySearchable() != (h.GetId() != "short") {
			r.errorf("%s: partly searchable is %v", h.GetId(), h.GetPartlySearchable())
		}
	}
	// The mark goes with the text, and a set of fields leaves it.
	r.apply("s", set("text", fields{"kind": texts("x")}), post("names", 3, names{"Nora"}, nil, "invoice"))
	for _, h := range r.same(r.query("", []string{"*"}, "s"), 0) {
		if h.GetPartlySearchable() != (h.GetId() == "text") {
			r.errorf("%s after a change: partly searchable is %v", h.GetId(), h.GetPartlySearchable())
		}
	}
}

// bounds holds the two bounds of what an Apply writes. A document of 1,600 pieces of one text, each with 120 words of some 390 bytes
// beside it (the kit's declaration names beside_text 120), takes more than a document keeps beside its places: alone it is written and
// marked. Two of them in one request are more than a request writes: nothing of them stays.
func bounds(r *run) {
	var text strings.Builder
	for i := range 120 {
		fmt.Fprintf(&text, "%s%05d ", strings.Repeat("w", 385), i)
	}
	text.WriteString(strings.Repeat("a ", words.MaxRepeat*1600))
	apply := func(ids ...string) (*connect.Response[searchv1alpha1.ApplyResponse], error) {
		var changes []*searchv1alpha1.Change
		for _, id := range ids {
			r.ids["s"][id] = true
			changes = append(changes, put(doc(id, 1, nil, text.String())))
		}
		// The model is not asked: it takes too long over documents of this size.
		return r.c.Write.Apply(r.ctx, connect.NewRequest(&searchv1alpha1.ApplyRequest{Scope: r.scope("s"), NextState: []byte("state"), Changes: changes}))
	}
	r.ids["s"] = map[string]bool{}
	_, err := apply("one", "two")
	r.refused("two documents over the bound of a request", err, connect.CodeInvalidArgument, search.ReasonArgument, "changes")
	cur, err := r.c.Write.GetCursor(r.ctx, connect.NewRequest(&searchv1alpha1.GetCursorRequest{Scope: r.scope("s")}))
	r.must("GetCursor", err)
	if rev := cur.Msg.GetCursor().GetRevision(); rev != 0 {
		r.errorf("after a refused request the revision is %d", rev)
	}
	got, err := apply("one")
	r.must("Apply of one document", err)
	if ids := fmt.Sprint(got.Msg.GetPartlySearchableIds()); ids != "[one]" {
		r.errorf("the partly searchable documents are %s", ids)
	}
	r.revision["s"] = 1
	res, err := r.c.Read.Search(r.ctx, connect.NewRequest(&searchv1alpha1.SearchRequest{Query: r.query(strings.Repeat("w", 385)+"00001 a", []string{"*"}, "s")}))
	r.must("Search", err)
	if hits := res.Msg.GetHits(); len(hits) != 1 || hits[0].GetId() != "one" {
		r.errorf("the words of one document: %s", brief(hits))
	}
}

// baseForms holds the bound of a request to what is written, the base forms with it: each of the 2,000 words of one of these documents
// is different, and has a base form in English and in Dutch. 200 such documents count some 27 MiB by their words as written, under the
// bound, and nearly three times that, over it, with their base forms.
func baseForms(r *run) {
	const letters = "bcdfghklmnprst"
	var text strings.Builder
	for i := range 2000 {
		// A word of 62 letters: a stemmer leaves a word of some hundreds as it is.
		fmt.Fprintf(&text, "%s%c%c%cing ", strings.Repeat("ab", 28), letters[i%14], letters[i/14%14], letters[i/196])
	}
	var changes []*searchv1alpha1.Change
	for i := range 200 {
		changes = append(changes, put(doc(fmt.Sprint(i), 1, nil, text.String())))
	}
	_, err := r.c.Write.Apply(r.ctx, connect.NewRequest(&searchv1alpha1.ApplyRequest{Scope: r.scope("s"), NextState: []byte("state"), Changes: changes}))
	r.refused("documents over the bound of a request by their base forms", err, connect.CodeInvalidArgument, search.ReasonArgument, "changes")
	if rev := r.cursor("s").GetRevision(); rev != 0 {
		r.errorf("after a refused request the revision is %d", rev)
	}
}

// manyPlaces asks for a phrase of names beside a word that 16,000 places of one document hold. Each of those places is asked where the
// phrase stands: the time of that may not grow with the number of places of the document, or the whole would take minutes.
func manyPlaces(r *run) {
	const n = 16_000
	pages := make([]string, n)
	for i := range pages {
		pages[i] = "gamma"
	}
	// The model is not asked: it walks the places of a document for each of them.
	_, err := r.c.Write.Apply(r.ctx, connect.NewRequest(&searchv1alpha1.ApplyRequest{Scope: r.scope("s"), NextState: []byte("state"),
		Changes: []*searchv1alpha1.Change{post("many", 1, names{"alpha beta", "delta", "epsilon"}, nil, pages...)}}))
	r.must("Apply", err)
	r.revision["s"], r.ids["s"] = 1, map[string]bool{"many": true}
	for q, places := range map[string]int64{
		`"alpha beta" gamma`:    n, // the places of the text, which have the names beside them
		`"delta epsilon" gamma`: 0, // the words of two names: the phrase stands nowhere
	} {
		start := time.Now()
		res, err := r.c.Read.Search(r.ctx, connect.NewRequest(&searchv1alpha1.SearchRequest{Query: r.query(q, []string{"*"}, "s")}))
		r.must("Search "+q, err)
		var got int64
		if hits := res.Msg.GetHits(); len(hits) == 1 {
			got = hits[0].GetPlaces()
		}
		if got != places {
			r.errorf("%s: %d places, want %d", q, got, places)
		}
		if took := time.Since(start); took > 20*time.Second {
			r.errorf("%s took %s", q, took)
		}
	}
}

// manyNames holds the names of a mail to 600 people, more than one place takes: each name stays whole, and names alone find it.
func manyNames(r *run) {
	var to names
	for i := range 600 {
		to = append(to, fmt.Sprintf("person%d family%d of acme", i, i))
	}
	r.apply("s", post("a", 1, names{"Nora Kern"}, to, "invoice"))
	for q, want := range map[string]string{
		"nora person599":                "a",
		"person0 family599":             "a",
		`"person254 family254 of"`:      "a",
		`"person255 family255 of"`:      "a",
		`"person599 family599 of"`:      "a",
		`"family254 of acme person255"`: "",
		"invoice person0":               "a",
		"invoice person599":             "",
	} {
		r.finds(q, want)
	}
}

func languages(r *run) {
	in := func(id, language, s string) *searchv1alpha1.Change {
		d := doc(id, 1, nil, s)
		d.Parts[0].Language = language
		return put(d)
	}
	r.apply("s", in("en", "en", "two contracts were signed"), in("nl", "nl", "twee contracten getekend"), in("ru", "ru", "подписали договоры"), in("none", "", "his contracts and договоры"),
		in("odd", "xx", "these contracts"))
	find := func(q, want string, tags ...string) {
		x := r.query(q, []string{"*"}, "s")
		x.Languages = tags
		r.findsQuery(x, want)
	}
	find("contract", "odd none nl en")
	find("contract", "odd none en", "en")
	find("contract", "nl", "nl")
	find("договор", "ru none", "ru")
	find("договор", "ru none")
	find("договор", "", "en", "nl")
	find("contracten", "nl", "en")
	x := r.query("contract", []string{"*"}, "s")
	x.Languages = []string{"xx"}
	_, err := r.c.Read.Search(r.ctx, connect.NewRequest(&searchv1alpha1.SearchRequest{Query: x}))
	r.refused("a language that is not declared", err, connect.CodeInvalidArgument, search.ReasonArgument, "query.languages")
	// Pairs of a form and its base, both ways.
	for tag, pairs := range map[string]string{
		"en": "contracts/contract deliveries/delivery invoices/invoice signed/signs",
		"nl": "contracten/contract boeken/boek rekeningen/rekening",
		"ru": "договоры/договор квитанции/квитанция платежей/платежи",
	} {
		for i, p := range strings.Fields(pairs) {
			a, b, _ := strings.Cut(p, "/")
			scope := fmt.Sprint(tag, i)
			for id, w := range map[string]string{"a": a, "b": b} {
				d := doc(id, 1, nil, "x "+w+" y")
				d.Parts[0].Language = tag
				r.apply(scope, put(d))
			}
			for _, w := range []string{a, b} {
				q := r.query(w, []string{"*"}, scope)
				q.Languages = []string{tag}
				r.findsQuery(q, "b a")
			}
		}
	}
}

// The contract allows a document with no part at all: a query with no text finds it by its grant, its fields and its time.
func noText(r *run) {
	r.apply("s", put(doc("a", 30, fields{"kind": texts("photo"), "size": ints(5), "label": texts("new", "home"), "membership": elements(members{"folder": text("inbox")})})),
		put(doc("b", 20, fields{"kind": texts("photo"), "size": ints(50), "label": texts("home")})),
		put(doc("c", 40, fields{"kind": texts("event"), "size": ints(500), "membership": elements(members{"folder": text("work")})})),
		put(doc("d", 10, nil)))

	// The newest comes first, in the order of the best match too: without words no match is better.
	r.finds("", "c a b d")
	q := r.query("", []string{"*"}, "s")
	r.bestFirst(q, "c a b d")
	for _, h := range r.same(q, 1) {
		if h.GetFirst() != nil || h.GetPlaces() != 0 || h.GetPartlySearchable() {
			r.errorf("a document with no text has the hit %v", h)
		}
	}
	r.finds("photo", "") // a value of a field is no word of the document

	r.finds("", "a b", anyOf("kind", text("photo")))
	r.finds("", "c d", none(anyOf("kind", text("photo"))))
	r.finds("", "a b", anyOf("label", text("home")))
	r.finds("", "a b", between("size", integer(5), integer(500)))
	r.finds("", "c d", none(between("size", nil, integer(500))))
	r.finds("", "a", element("membership", memberIs("folder", text("inbox"))))
	r.finds("", "c b d", none(element("membership", memberIs("folder", text("inbox")))))
	q.TimeMs = &searchv1alpha1.Range{AtLeast: integer(20), Below: integer(40)}
	r.findsQuery(q, "a b")

	facets := &searchv1alpha1.FacetsRequest{Query: r.query("", []string{"*"}, "s"), Fields: []*searchv1alpha1.FacetField{
		{Field: "kind"}, {Field: "size"}, {Field: "label"}, {Field: "membership", Member: "folder"}}}
	if f := r.sameFacets(facets); f.GetDocuments() != 4 {
		r.errorf("Facets counts %d documents, want 4", f.GetDocuments())
	}
	facets.Query.Filters = []*searchv1alpha1.Filter{anyOf("kind", text("photo"))}
	r.sameFacets(facets)

	// A set of fields of such a document, and its removal.
	r.apply("s", set("d", fields{"kind": texts("photo")}))
	r.finds("", "a b d", anyOf("kind", text("photo")))
	r.apply("s", remove("a"))
	r.finds("", "c b d")
	r.finds("", "b d", anyOf("kind", text("photo")))
	r.finds("", "", anyOf("label", text("new")))
	facets.Query.Filters = nil
	if f := r.sameFacets(facets); f.GetDocuments() != 3 {
		r.errorf("Facets after a removal counts %d documents, want 3", f.GetDocuments())
	}
}

func filtersOnFields(r *run) {
	r.apply("s", put(doc("a", 40, fields{"kind": texts("mail"), "size": ints(5), "label": texts("open", "work"), "number": ints(1, 2, 3)}, "word")),
		put(doc("b", 30, fields{"kind": texts("Mail"), "size": ints(50), "due": ints(-1000), "label": texts("open")}, "word")),
		put(doc("c", 20, fields{"kind": texts(""), "size": ints(-5), "label": texts("open", "open", ""), "number": ints(3, 3)}, "word")),
		put(doc("d", 10, nil, "word")))
	for _, text := range []string{"", "word"} {
		find := func(want string, f ...*searchv1alpha1.Filter) { r.finds(text, want, f...) }
		find("a", anyOf("kind", sv("mail")))
		find("a b", anyOf("kind", sv("mail"), sv("Mail"), sv("x")))
		find("c", anyOf("kind", sv("")))
		find("b c d", none(anyOf("kind", sv("mail"))))
		find("a", anyOf("label", sv("work"), sv("none")))
		find("a b c", anyOf("label", sv("open")))
		find("d", none(anyOf("label", sv("open"))))
		find("b c d", none(anyOf("label", sv("work"), sv("none"))))
		find("a c", anyOf("number", integer(3)))
		find("a", between("number", integer(2), integer(3)))
		find("b d", none(between("number", integer(3), nil)))
		find("a b", between("size", integer(5), nil))
		find("a c", between("size", nil, integer(50)))
		find("a", between("size", integer(-4), integer(50)))
		find("", between("size", integer(7), integer(7)))
		find("c d", none(between("size", integer(5), nil)))
		find("b", anyOf("due", integer(-1000)))
		find("a c d", none(anyOf("due", integer(-1000))))
		find("a", anyOf("label", sv("open")), anyOf("label", sv("work")))
		find("b c", anyOf("label", sv("open")), none(anyOf("label", sv("work"))))
	}
	at := func(want string, atLeast, below *searchv1alpha1.Value) {
		for _, text := range []string{"", "word"} {
			q := r.query(text, []string{"*"}, "s")
			q.TimeMs = &searchv1alpha1.Range{AtLeast: atLeast, Below: below}
			r.findsQuery(q, want)
		}
	}
	at("a b", integer(30), nil)
	at("c d", nil, integer(30))
	at("b", integer(30), integer(40))
}

func sv(s string) *searchv1alpha1.Value { return text(s) }

// The largest filters beside grants of few and of many pairs of a scope and a tenant: a query without words may be asked pair by pair, and
// no database takes any number of values in one statement.
func largestFilters(r *run) {
	r.apply("s0", put(doc("a", 2, fields{"kind": texts("v0"), "membership": elements(members{"folder": text("v0"), "seen": integer(0)})}, "word")),
		put(doc("b", 1, fields{"kind": texts("other")}, "word")))
	set := func(n int) (out []*searchv1alpha1.Value) {
		for i := range n {
			out = append(out, text(fmt.Sprint("v", i)))
		}
		return out
	}
	// As many values as a query may hold, spread over every filter, and over every condition of every filter on a group.
	var plain, grouped []*searchv1alpha1.Filter
	var conditions []*searchv1alpha1.MemberFilter
	for range search.MaxFilters {
		conditions = append(conditions, memberIs("folder", set(search.MaxSets/search.MaxFilters/search.MaxFilters)...))
	}
	for range search.MaxFilters {
		plain = append(plain, anyOf("kind", set(search.MaxSets/search.MaxFilters)...))
		grouped = append(grouped, element("membership", conditions...))
	}
	// One filter as long as it may be: what a reader may see, and beside it what the reader may not.
	long := set(search.MaxSet)
	hidden := long[1:]
	one := []*searchv1alpha1.Filter{anyOf("kind", long...), none(anyOf("kind", hidden...)), element("membership", memberIs("folder", long...)),
		none(element("membership", memberIs("folder", hidden...)))}
	grant := func(scopes, tenants int, f []*searchv1alpha1.Filter, text string) {
		var s, t []string
		for i := range scopes {
			s = append(s, fmt.Sprint("s", i))
		}
		t = append(t, "t")
		for i := 1; i < tenants; i++ {
			t = append(t, fmt.Sprint("t", i))
		}
		q := r.query(text, t, s...)
		q.Filters = f
		r.findsQuery(q, "a")
	}
	for _, f := range [][]*searchv1alpha1.Filter{plain, grouped, one} {
		for _, n := range [][2]int{{1, 1}, {4, 5}, {7, 3}, {8, 4}, {32, 1}, {11, 3}, {search.MaxGrant, search.MaxGrant}} {
			grant(n[0], n[1], f, "")
		}
		grant(8, 4, f, "word")
	}
	// The last value of the longest list counts, on both sides: no list is cut.
	last := long[search.MaxSet-1]
	r.apply("s0", put(doc("z", 0, fields{"kind": texts(last.GetText()), "membership": elements(members{"folder": last})}, "word")))
	for _, wanted := range []string{"", "word"} {
		q := r.query(wanted, []string{"t"}, "s0")
		for _, c := range []struct {
			want string
			f    *searchv1alpha1.Filter
		}{{"a z", one[0]}, {"a b", one[1]}, {"a z", one[2]}, {"a b", one[3]}} {
			q.Filters = []*searchv1alpha1.Filter{c.f}
			r.findsQuery(q, c.want)
		}
	}
	// One value more in all filters together.
	q := r.query("", []string{"t"}, "s0")
	q.Filters = append(slices.Clone(plain[1:]), anyOf("kind", set(search.MaxSets/search.MaxFilters+1)...))
	_, err := r.c.Read.Search(r.ctx, connect.NewRequest(&searchv1alpha1.SearchRequest{Query: q}))
	r.refused("Search with too many values in all", err, connect.CodeInvalidArgument, search.ReasonArgument, "query.filters")
}

func filtersOnGroups(r *run) {
	in := func(folder string, flags ...int64) members {
		m := members{}
		if folder != "" {
			m["folder"] = text(folder)
		}
		for i, n := range flags {
			m[[]string{"seen", "flagged"}[i]] = integer(n)
		}
		return m
	}
	r.apply("s", put(doc("a", 5, fields{"membership": elements(in("inbox", 0, 1), in("work", 1, 0))}, "word")),
		put(doc("b", 4, fields{"membership": elements(in("inbox", 1), in("trash", 0))}, "word")),
		put(doc("c", 3, fields{"membership": elements(in("", 0), in("inbox"))}, "word")),
		put(doc("d", 2, nil, "word")),
		put(doc("e", 1, fields{"participant": elements(members{"role": text("from"), "address": text("a@x")}, members{"role": text("to"), "address": text("b@x")}, members{"role": text("to"), "address": text("b@x")})}, "word")))
	folder := func(s ...string) *searchv1alpha1.MemberFilter {
		m := &searchv1alpha1.ValueSet{}
		for _, x := range s {
			m.Values = append(m.Values, text(x))
		}
		return &searchv1alpha1.MemberFilter{Member: "folder", Condition: &searchv1alpha1.MemberFilter_AnyOf{AnyOf: m}}
	}
	for _, wanted := range []string{"", "word"} {
		find := func(want string, f ...*searchv1alpha1.Filter) { r.finds(wanted, want, f...) }
		find("a b c", element("membership", folder("inbox")))
		find("a", element("membership", folder("inbox"), memberIs("seen", integer(0)))) // its flag, not another folder's
		find("a b", element("membership", memberIs("seen", integer(1))))
		find("a", element("membership", folder("work"), memberIs("seen", integer(1)), memberIs("flagged", integer(0))))
		find("", element("membership", folder("work"), memberIs("flagged", integer(1))))
		find("b c d e", none(element("membership", folder("inbox"), memberIn("seen", nil, integer(1)))))
		find("a c d e", none(element("membership", folder("trash"))))
		find("d e", none(element("membership", folder("inbox", "work"))))
		find("a", element("membership", memberIn("seen", integer(0), nil), memberIn("flagged", integer(1), integer(2))))
		find("a", element("membership", folder("inbox")), element("membership", folder("work")))
		find("", element("membership", folder("inbox"), folder("work")))
		find("e", element("participant", memberIs("role", text("to")), memberIs("address", text("b@x"))))
		find("", element("participant", memberIs("role", text("to")), memberIs("address", text("a@x"))))
	}
}

func undeclared(r *run) {
	r.apply("s", put(doc("a", 1, nil, "alpha")))
	for _, c := range []struct {
		path string
		f    *searchv1alpha1.Filter
	}{
		{"query.filters.field", anyOf("colour", text("x"))},
		{"query.filters.field", anyOf("tenant", text("x"))},
		{"query.filters.field", anyOf("", text("x"))},
		{"query.filters", &searchv1alpha1.Filter{Field: "kind"}},
		{"query.filters.any_of", anyOf("kind")},
		{"query.filters.any_of", anyOf("kind", integer(1))},
		{"query.filters.any_of", anyOf("size", text("1"))},
		{"query.filters.any_of", anyOf("membership", text("x"))},
		{"query.filters.any_of", anyOf("size", make([]*searchv1alpha1.Value, search.MaxSet+1)...)},
		{"query.filters.range", between("kind", integer(1), nil)},
		{"query.filters.range", between("size", text("1"), nil)},
		{"query.filters.range", between("size", nil, nil)},
		{"query.filters.element", element("kind", memberIs("folder", text("x")))},
		{"query.filters.element", element("membership")},
		{"query.filters.element.members.member", element("membership", memberIs("colour", text("x")))},
		{"query.filters.element.members.any_of", element("membership", memberIs("seen", text("x")))},
		{"query.filters.element.members.range", element("membership", memberIn("folder", integer(1), nil))},
	} {
		q := r.query("alpha", []string{"*"}, "s")
		q.Filters = []*searchv1alpha1.Filter{c.f}
		if a := c.f.GetAnyOf().GetValues(); len(a) > search.MaxSet {
			for i := range a {
				a[i] = integer(int64(i))
			}
		}
		_, err := r.c.Read.Search(r.ctx, connect.NewRequest(&searchv1alpha1.SearchRequest{Query: q}))
		r.refused(fmt.Sprintf("Search with %v", c.f.GetField()), err, connect.CodeInvalidArgument, search.ReasonArgument, c.path)
		_, err = r.c.Read.Facets(r.ctx, connect.NewRequest(&searchv1alpha1.FacetsRequest{Query: q}))
		r.refused(fmt.Sprintf("Facets with %v", c.f.GetField()), err, connect.CodeInvalidArgument, search.ReasonArgument, c.path)
	}
	for _, c := range []struct{ field, member, path string }{{"colour", "", "fields.field"}, {"note", "", "fields.field"}, {"membership", "", "fields.member"}, {"membership", "colour", "fields.member"},
		{"membership", "flagged", "fields.field"}, {"kind", "x", "fields.member"}} {
		_, err := r.c.Read.Facets(r.ctx, connect.NewRequest(&searchv1alpha1.FacetsRequest{Query: r.query("", []string{"*"}, "s"), Fields: []*searchv1alpha1.FacetField{{Field: c.field, Member: c.member}}}))
		r.refused("Facets of "+c.field+"."+c.member, err, connect.CodeInvalidArgument, search.ReasonArgument, c.path)
	}
	q := r.query("alpha", []string{"*"}, "s")
	for range search.MaxFilters + 1 {
		q.Filters = append(q.Filters, none(anyOf("kind", text("x"))))
	}
	_, err := r.c.Read.Search(r.ctx, connect.NewRequest(&searchv1alpha1.SearchRequest{Query: q}))
	r.refused("17 filters", err, connect.CodeInvalidArgument, search.ReasonArgument, "query.filters")
	q.Filters = q.Filters[1:]
	r.findsQuery(q, "a")
	q = r.query("alpha", []string{"*"}, "s")
	q.TimeMs = &searchv1alpha1.Range{}
	_, err = r.c.Read.Search(r.ctx, connect.NewRequest(&searchv1alpha1.SearchRequest{Query: q}))
	r.refused("a time without a bound", err, connect.CodeInvalidArgument, search.ReasonArgument, "query.time_ms")
}

func facets(r *run) {
	var cs []*searchv1alpha1.Change
	for i := range 130 {
		cs = append(cs, put(doc(fmt.Sprintf("d%03d", i), int64(i), fields{"kind": texts(fmt.Sprintf("k%03d", i)), "size": ints(int64(i % 4)), "label": texts("all", fmt.Sprint("m", i%3), "all"),
			"number": ints(-1, int64(i%2)), "membership": elements(members{"folder": text("inbox"), "seen": integer(int64(i % 2))}, members{"folder": text("inbox")})}, "word", fmt.Sprint("word odd", i%2))))
	}
	cs = append(cs, put(doc("bare", 1000, nil, "word")))
	r.apply("s", cs...)
	ask := func(q *searchv1alpha1.Query, limit int32, want string, field, member string) {
		f := r.sameFacets(&searchv1alpha1.FacetsRequest{Query: q, Limit: limit, Fields: []*searchv1alpha1.FacetField{{Field: field, Member: member}}})
		var got []string
		if len(f.GetFacets()) == 1 {
			for _, v := range f.GetFacets()[0].GetValues() {
				if _, ok := v.GetValue().GetKind().(*searchv1alpha1.Value_Text); ok {
					got = append(got, fmt.Sprintf("%s=%d", v.GetValue().GetText(), v.GetDocuments()))
				} else {
					got = append(got, fmt.Sprintf("%d=%d", v.GetValue().GetInt(), v.GetDocuments()))
				}
			}
		}
		if s := strings.Join(got, " "); s != want {
			r.errorf("%s.%s: %s, want %s", field, member, s, want)
		}
	}
	for _, wanted := range []string{"", "word"} {
		q := r.query(wanted, []string{"*"}, "s")
		ask(q, 0, "0=33 1=33 2=32 3=32", "size", "")
		ask(q, 0, "all=130 m0=44 m1=43 m2=43", "label", "")
		ask(q, 2, "all=130 m0=44", "label", "")
		ask(q, 0, "-1=130 0=65 1=65", "number", "")
		ask(q, 0, "inbox=130", "membership", "folder")
		ask(q, 0, "0=65 1=65", "membership", "seen")
		ask(q, 3, "k000=1 k001=1 k002=1", "kind", "")
		for limit, n := range map[int32]int{100: 100, 1000: 100, 0: 20} {
			f := r.sameFacets(&searchv1alpha1.FacetsRequest{Query: q, Limit: limit, Fields: []*searchv1alpha1.FacetField{{Field: "kind"}, {Field: "size"}, {Field: "kind"}}})
			if len(f.GetFacets()) != 3 || len(f.GetFacets()[0].GetValues()) != n || f.GetDocuments() != 131 {
				r.errorf("a limit of %d: %d facets, %d documents", limit, len(f.GetFacets()), f.GetDocuments())
			}
		}
	}
	ask(r.query("odd1", []string{"*"}, "s"), 0, "1=33 3=32", "size", "")
	ask(r.query("word -odd1", []string{"*"}, "s"), 0, "0=33 2=32", "size", "")
	ask(r.query("absent", []string{"*"}, "s"), 0, "", "size", "")
	_, err := r.c.Read.Facets(r.ctx, connect.NewRequest(&searchv1alpha1.FacetsRequest{Query: r.query("", []string{"*"}, "s"), Limit: -1}))
	r.refused("a limit below 0", err, connect.CodeInvalidArgument, search.ReasonArgument, "limit")
}

func pagesCase(r *run) {
	for _, scope := range []string{"s", "s2"} {
		var cs []*searchv1alpha1.Change
		for i := range 230 {
			d := doc(fmt.Sprint("d", i), int64(i/50), nil, "word") // many of one time, and one id in both scopes
			d.Tenant = []string{"t", "u"}[i%2]
			cs = append(cs, put(d))
		}
		r.apply(scope, cs...)
	}
	for _, wanted := range []string{"", "word"} {
		for _, tenants := range [][]string{{"*"}, {"u"}, {"t", "u"}} {
			for _, scopes := range [][]string{{"s"}, {"s", "s2"}, {"s2", "s", "s"}} {
				for _, size := range []int32{0, 7, 200, 1000} {
					r.same(r.query(wanted, tenants, scopes...), size)
				}
			}
		}
	}
	r.same(r.query("word", []string{"u"}, "s"), 1)
	r.same(r.query("", []string{"u"}, "s"), 2)
	for size, want := range map[int32]int{0: 50, 200: 200, 201: 200, 1 << 30: 200} {
		p, err := r.c.Read.Search(r.ctx, connect.NewRequest(&searchv1alpha1.SearchRequest{Query: r.query("word", []string{"*"}, "s"), PageSize: size}))
		r.must("Search", err)
		if len(p.Msg.GetHits()) != want {
			r.errorf("a page size of %d gives %d hits, want %d", size, len(p.Msg.GetHits()), want)
		}
	}
	_, err := r.c.Read.Search(r.ctx, connect.NewRequest(&searchv1alpha1.SearchRequest{Query: r.query("word", []string{"*"}, "s"), PageSize: -1}))
	r.refused("a page size below 0", err, connect.CodeInvalidArgument, search.ReasonArgument, "page_size")
}

func tokens(r *run) {
	r.apply("s", put(doc("a", 2, nil, "alpha beta")), put(doc("b", 1, nil, "alpha beta")))
	p, err := r.c.Read.Search(r.ctx, connect.NewRequest(&searchv1alpha1.SearchRequest{Query: r.query("alpha", []string{"*"}, "s"), PageSize: 1}))
	r.must("Search", err)
	token := p.Msg.GetNextPageToken()
	try := func(what string, q *searchv1alpha1.Query, token []byte) {
		_, err := r.c.Read.Search(r.ctx, connect.NewRequest(&searchv1alpha1.SearchRequest{Query: q, PageSize: 1, PageToken: token}))
		r.refused(what, err, connect.CodeInvalidArgument, search.ReasonArgument, "page_token")
	}
	try("the token of other words", r.query("beta", []string{"*"}, "s"), token)
	try("the token of another scope", r.query("alpha", []string{"*"}, "s", "s2"), token)
	filtered := r.query("alpha", []string{"*"}, "s")
	filtered.Filters = []*searchv1alpha1.Filter{none(anyOf("kind", text("x")))}
	try("the token of other filters", filtered, token)
	try("a token of nothing", r.query("alpha", []string{"*"}, "s"), []byte("x"))
	try("a token that lost its end", r.query("alpha", []string{"*"}, "s"), token[:len(token)-1])
	try("a token with more behind it", r.query("alpha", []string{"*"}, "s"), append(slices.Clone(token), 0))
	// Another page size is the same query.
	p, err = r.c.Read.Search(r.ctx, connect.NewRequest(&searchv1alpha1.SearchRequest{Query: r.query("alpha", []string{"*"}, "s"), PageSize: 5, PageToken: token}))
	r.must("the next page, larger", err)
	if h := p.Msg.GetHits(); len(h) != 1 || h[0].GetId() != "b" {
		r.errorf("the next page is %s", brief(h))
	}
}

func marks(r *run) {
	mark := func(query, in string, want ...string) {
		var got []string
		end := int64(0)
		for _, s := range r.sameMark(&searchv1alpha1.MarkRequest{Query: query, Text: in, Language: "en"}) {
			if s.GetStart() < end || s.GetEnd() <= s.GetStart() || s.GetEnd() > int64(len(in)) {
				r.errorf("Mark %q in %q: the span %v", query, in, s)
				return
			}
			end = s.GetEnd()
			got = append(got, in[s.GetStart():s.GetEnd()])
		}
		if !slices.Equal(got, want) {
			r.errorf("Mark %q in %q: %q, want %q", query, in, got, want)
		}
	}
	mark("strasse", "Die Straße, die STRASSE", "Straße", "STRASSE")
	mark("ete", "İİ: e\u0301te\u0301 и été", "e\u0301te\u0301", "été") // the text is longer than its folded form
	mark("contract", "two contracts, one Contract", "contracts", "Contract")
	mark(`"contract"`, "two contracts, one Contract", "Contract")
	mark(`"blue whale"`, "a blue, WHALE; whale blue whale", "blue", "WHALE", "blue", "whale")
	mark("contr* whale", "contractor and whale", "contractor", "whale")
	mark(`"a b" "b c"`, "x a b c a b", "a", "b", "c", "a", "b") // a word of two phrases is marked once
	mark("blue OR red -whale", "blue red whale", "blue", "red")
	mark("-whale", "a whale")
	mark("", "a whale")
	mark("???", "a whale")
	mark("whale", "")
	mark("cof*", "co coffee", "coffee")
	mark("7", "№7 x² ½", "7")
	for _, q := range hostile {
		r.sameMark(&searchv1alpha1.MarkRequest{Query: q, Text: "Alpha, beta; alphabet 'alpha' \x00 exact"})
	}
	refuse := func(what, path string, m *searchv1alpha1.MarkRequest) {
		_, err := r.c.Read.Mark(r.ctx, connect.NewRequest(m))
		r.refused(what, err, connect.CodeInvalidArgument, search.ReasonArgument, path)
	}
	refuse("Mark of a long query", "query", &searchv1alpha1.MarkRequest{Query: strings.Repeat("a", search.MaxQueryText+1)})
	refuse("Mark of 65 words", "query", &searchv1alpha1.MarkRequest{Query: strings.Repeat("a ", search.MaxQueryWords+1)})
	refuse("Mark of a short beginning", "query", &searchv1alpha1.MarkRequest{Query: "co*"})
	refuse("Mark in a language that is not declared", "languages", &searchv1alpha1.MarkRequest{Languages: []string{"xx"}})
	refuse("Mark in a long text", "text", &searchv1alpha1.MarkRequest{Text: strings.Repeat("a", search.MaxMarkText+1)})
	refuse("Mark in a part with a long name", "part", &searchv1alpha1.MarkRequest{Part: strings.Repeat("p", search.MaxPartName+1)})
	refuse("Mark with a hint that is no tag", "language", &searchv1alpha1.MarkRequest{Language: "Dutch!"})
}

func erase(r *run) {
	c, err := r.c.Write.Capabilities(r.ctx, connect.NewRequest(&searchv1alpha1.CapabilitiesRequest{}))
	r.must("Capabilities", err)
	r.apply("s", put(doc("a", 2, fields{"label": texts("x")}, "alpha")), put(doc("b", 1, nil, "beta gone")))
	r.apply("s", remove("b"), put(doc("a", 2, fields{"label": texts("y")}, "alpha anew")))
	_, err = r.c.Write.Erase(r.ctx, connect.NewRequest(&searchv1alpha1.EraseRequest{}))
	if !c.Msg.GetErase() {
		r.refused("Erase of a driver that does not serve it", err, connect.CodeUnimplemented, search.ReasonRule, "")
		r.note = "the driver does not serve Erase"
	} else if err != nil {
		reason, _ := refusal.Reason(err)
		r.fatalf("Erase: %s/%s", connect.CodeOf(err), reason)
	}
	r.finds("alpha", "a", anyOf("label", text("y")))
	r.finds("gone", "")
	r.finds("", "a")
	r.apply("s", put(doc("b", 1, nil, "beta again")))
	r.finds("again OR anew", "a b")
	if c := r.cursor("s"); c.GetRevision() != 3 {
		r.errorf("the cursor is at %d", c.GetRevision())
	}
}

const bestOrder = searchv1alpha1.Order_ORDER_BEST_MATCH

// bestFirst holds a query over scopes of the case, in the order of the best match, to the ids it must find and to the model.
func (r *run) bestFirst(q *searchv1alpha1.Query, want string) {
	var ids []string
	for _, h := range r.same(q, 0, bestOrder) {
		ids = append(ids, h.GetId())
	}
	if got := strings.Join(ids, " "); got != want {
		r.errorf("%q %v, best match first, finds %q, want %q", q.GetText(), q.GetFilters(), got, want)
	}
	for _, size := range []int32{1, 2} {
		r.same(q, size, bestOrder)
	}
}

func bestMatch(r *run) {
	of := func(id string, time int64, pages ...string) *searchv1alpha1.Change {
		return put(doc(id, time, fields{"kind": texts("x")}, pages...))
	}
	r.apply("s",
		of("common", 9, "apple and some more words here"),
		of("rare", 1, "kiwi and some more words here"),
		of("both", 2, "kiwi apple some more words here"),
		of("short", 3, "apple"),
		of("long", 8, "apple "+strings.Repeat("filler ", 60)),
		of("twice", 4, "apple and some more words here", "apple and some more words here"),
		of("older", 5, "apple and some more words here"),
		of("none", 10, "banana"),
	)
	q := func(text string) *searchv1alpha1.Query { return r.query(text, []string{"t"}, "s") }
	// The rarer word counts more; a much shorter text more than a word in two places, which counts more than one; equal ones are newest first.
	r.bestFirst(q("apple OR kiwi"), "both rare short twice common older long")
	r.bestFirst(q("apple"), "short twice common older both long")
	r.bestFirst(q("apple kiwi"), "both")
	r.bestFirst(q("apple -kiwi"), "short twice common older long")
	r.bestFirst(q(`"some more" OR kiwi`), "both rare twice common older")
	// Without words there is no better match.
	r.bestFirst(q(""), "none common long older twice short both rare")

	// Only what the query admits is weighed: documents of another tenant and of another scope change nothing, though they make the rare
	// word the common one.
	var other []*searchv1alpha1.Change
	for i := range 30 {
		d := doc(fmt.Sprint("o", i), int64(i), nil, "kiwi")
		d.Tenant = "u"
		other = append(other, put(d))
	}
	r.apply("s", other...)
	r.apply("s2", of("k", 1, "kiwi"))
	r.bestFirst(q("apple OR kiwi"), "both rare short twice common older long")
	filtered := q("apple OR kiwi")
	filtered.Filters = []*searchv1alpha1.Filter{anyOf("kind", text("x"))}
	r.bestFirst(filtered, "both rare short twice common older long")

	// A token is for its order.
	for _, orders := range [][2]searchv1alpha1.Order{{0, bestOrder}, {bestOrder, 0}} {
		p, err := r.c.Read.Search(r.ctx, connect.NewRequest(&searchv1alpha1.SearchRequest{Query: q("apple"), PageSize: 1, Order: orders[0]}))
		r.must("Search", err)
		_, err = r.c.Read.Search(r.ctx, connect.NewRequest(&searchv1alpha1.SearchRequest{Query: q("apple"), PageSize: 1, Order: orders[1], PageToken: p.Msg.GetNextPageToken()}))
		r.refused("the token of another order", err, connect.CodeInvalidArgument, search.ReasonArgument, "page_token")
	}
	_, err := r.c.Read.Search(r.ctx, connect.NewRequest(&searchv1alpha1.SearchRequest{Query: q("apple"), Order: 99}))
	// A number that the enum does not declare is an unknown name: the server refuses it before the engine sees it.
	r.refused("an order that is not one", err, connect.CodeInvalidArgument, codec.ReasonUnknownName, "order")
}

func bestMatchIsBounded(r *run) {
	// The oldest is the shortest, so it would be first; it is one more than is ranked.
	cs := []*searchv1alpha1.Change{put(doc("old", 0, fields{"kind": texts("old")}, "word"))}
	for i := range search.MaxRanked {
		cs = append(cs, put(doc(fmt.Sprint("d", i), int64(i+1), nil, "word and more")))
	}
	for part := range slices.Chunk(cs, search.MaxChanges) {
		r.apply("s", part...)
	}
	ask := func(q *searchv1alpha1.Query) *searchv1alpha1.SearchResponse {
		req := &searchv1alpha1.SearchRequest{Query: q, PageSize: 3, Order: bestOrder}
		want, err := r.m.Search(r.ctx, connect.NewRequest(req))
		r.must("the model's Search", err)
		got, err := r.c.Read.Search(r.ctx, connect.NewRequest(req))
		r.must("Search", err)
		same := slices.EqualFunc(got.Msg.GetHits(), want.Msg.GetHits(), func(a, b *searchv1alpha1.Hit) bool { return proto.Equal(a, b) })
		if !same || got.Msg.GetRankingCut() != want.Msg.GetRankingCut() {
			r.errorf("Search %v, best match first:\n   got %s cut=%v\n  want %s cut=%v", q, brief(got.Msg.GetHits()), got.Msg.GetRankingCut(), brief(want.Msg.GetHits()), want.Msg.GetRankingCut())
		}
		return got.Msg
	}
	q := r.query("word", []string{"*"}, "s")
	if a := ask(q); !a.GetRankingCut() || len(a.GetHits()) != 3 || a.GetHits()[0].GetId() == "old" {
		r.errorf("more documents than are ranked: %s, cut=%v", brief(a.GetHits()), a.GetRankingCut())
	}
	q.Filters = []*searchv1alpha1.Filter{anyOf("kind", text("old"))}
	if a := ask(q); a.GetRankingCut() || len(a.GetHits()) != 1 || a.GetHits()[0].GetId() != "old" {
		r.errorf("a filter that admits the oldest alone: %s, cut=%v", brief(a.GetHits()), a.GetRankingCut())
	}
}
