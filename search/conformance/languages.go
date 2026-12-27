package conformance

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"

	"atoom.id/search"
	searchv1alpha1 "atoom.id/search/gen/atoom/search/v1alpha1"
	"atoom.id/search/words"
)

// EveryLanguage is a declaration with every language that the words library knows, for RunEveryLanguage.
func EveryLanguage() []byte {
	b, err := protojson.Marshal(&searchv1alpha1.Declaration{Languages: words.Known(), ExactParts: []string{"from"}, BesideNames: search.MaxBeside, BesideText: search.MaxBeside, Fields: []*searchv1alpha1.FieldDeclaration{
		{Name: "label", Type: searchv1alpha1.FieldType_FIELD_TYPE_TEXT, Many: true, Facet: true}}})
	if err != nil {
		panic(err)
	}
	return b
}

// widest gives n words of two letters with an accent, each different, which get the most base forms that a query of n words can have.
func widest(n int) (out []string) {
	for i := range n {
		out = append(out, fmt.Sprintf("é%c%c", 'a'+i%26, 'a'+i/26))
	}
	return out
}

// RunEveryLanguage holds a driver that was started under EveryLanguage to the limits of a request where they weigh most: a word of a query
// that names no language has dozens of base forms, and a place is cut by its bytes. A driver's own tests call it.
func RunEveryLanguage(ctx context.Context, c Clients) error {
	const scope = "every-language"
	all := widest(search.MaxQueryWords)
	put := func(id, text string) *searchv1alpha1.Change {
		return put(&searchv1alpha1.Document{Id: id, Tenant: "t", Fields: map[string]*searchv1alpha1.FieldValue{"label": {Values: []*searchv1alpha1.Value{{Kind: &searchv1alpha1.Value_Text{Text: "l0"}}}}},
			Parts: []*searchv1alpha1.Part{{Text: text}}})
	}
	var long strings.Builder // different words with an accent: the most bytes for a word
	for i := range 3 * words.MaxWords {
		fmt.Fprintf(&long, "é%s%04d%s ", string(rune('a'+i%26)), i, strings.Repeat("abcdefghij", i%4))
		fmt.Fprintf(&long, "%sé%s ", strings.Repeat(string(rune('a'+i%26)), 1+i%30), strings.Repeat(string(rune('a'+i/26%26)), 1+i/676%30))
	}
	changes := []*searchv1alpha1.Change{put("all", strings.Join(all, " ")), put("but one", strings.Join(all[1:], " ")), put("one", all[0]), put("long", "zebra "+long.String()+" giraffe")}
	if _, err := c.Write.Apply(ctx, connect.NewRequest(&searchv1alpha1.ApplyRequest{Scope: scope, Changes: changes})); err != nil {
		return fmt.Errorf("apply: %w", err)
	}
	// The fullest rows: a text and names that fill their places, with as much beside them as a place takes. It is in a scope of its own,
	// which no query here reads.
	full := &searchv1alpha1.Document{Id: "full", Tenant: "t", Parts: []*searchv1alpha1.Part{{Text: long.String()}, {Name: "from", Text: long.String()}, {Name: "from", Position: 1, Text: long.String()}}}
	a, err := c.Write.Apply(ctx, connect.NewRequest(&searchv1alpha1.ApplyRequest{Scope: scope + "-full", Changes: []*searchv1alpha1.Change{
		{Kind: &searchv1alpha1.Change_Put{Put: full}}}}))
	if err != nil {
		return fmt.Errorf("apply the fullest places: %w", err)
	}
	if got := a.Msg.GetPartlySearchableIds(); !slices.Equal(got, []string{"full"}) {
		return fmt.Errorf("the fullest places: the partly searchable documents are %v", got)
	}
	// The largest grant and the most filters stand beside the words.
	grant := &searchv1alpha1.Query{}
	for i := range search.MaxGrant - 1 {
		grant.Scopes, grant.Tenants = append(grant.Scopes, fmt.Sprint("s", i)), append(grant.Tenants, fmt.Sprint("t", i))
	}
	grant.Scopes, grant.Tenants = append(grant.Scopes, scope), append(grant.Tenants, "t")
	for range search.MaxFilters {
		set := &searchv1alpha1.ValueSet{}
		for i := range search.MaxSets / search.MaxFilters {
			set.Values = append(set.Values, &searchv1alpha1.Value{Kind: &searchv1alpha1.Value_Text{Text: fmt.Sprint("l", i)}})
		}
		grant.Filters = append(grant.Filters, &searchv1alpha1.Filter{Field: "label", Condition: &searchv1alpha1.Filter_AnyOf{AnyOf: set}})
	}
	begun := func(w string) string { return w + "*" }
	var errs []error
	for _, q := range []struct{ what, text, want string }{
		{"64 words", strings.Join(all, " "), "all"},
		{"64 words, any of them", strings.Join(all, " OR "), "all, but one, one"},
		{"a word without 63 others", all[0] + " -" + strings.Join(all[1:], " -"), "one"},
		{"a phrase of 64 words", `"` + strings.Join(all, " ") + `"`, "all"},
		{"64 beginnings", strings.Join(each(all, begun), " "), "all"},
		{"64 beginnings, any of them", strings.Join(each(all, begun), " OR "), "all, but one, one"},
		{"a word before every cut", "zebra", "long"},
		{"a word after every cut", "giraffe", "long"},
		{"two pieces of one text", "zebra giraffe", "long"},
	} {
		if len(q.text) > search.MaxQueryText {
			return fmt.Errorf("the kit: %s has %d bytes", q.what, len(q.text))
		}
		grant.Text = q.text
		begin := time.Now()
		r, err := c.Read.Search(ctx, connect.NewRequest(&searchv1alpha1.SearchRequest{Query: grant}))
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", q.what, err))
			continue
		}
		var got []string
		for _, h := range r.Msg.GetHits() {
			if h.GetId() != "long" || q.want == "long" { // its made-up words may meet the others in some language
				got = append(got, h.GetId())
			}
		}
		slices.Sort(got)
		if s := strings.Join(got, ", "); s != q.want {
			errs = append(errs, fmt.Errorf("%s: finds %q, want %q", q.what, s, q.want))
		}
		// An answer takes under half a second; the bound catches a question that a database runs the wrong way round. It leaves room for
		// the race detector, under which SQLite in Go is some 25 times slower, on a busy machine.
		if took := time.Since(begin); took > 30*time.Second {
			errs = append(errs, fmt.Errorf("%s: an answer from four documents took %s", q.what, took.Round(time.Millisecond)))
		}
	}
	return errors.Join(errs...)
}

func each(in []string, f func(string) string) (out []string) {
	for _, s := range in {
		out = append(out, f(s))
	}
	return out
}
