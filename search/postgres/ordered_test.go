package postgres_test

import (
	"testing"

	"connectrpc.com/connect"

	"atoom.id/search"
	searchv1alpha1 "atoom.id/search/gen/atoom/search/v1alpha1"
)

// A page with a long list is read in the order of an index, for which the driver changes a setting of the planner. A read after it, on the
// same connections, does not have the setting, and the pages are the same.
func TestALongListLeavesNoSetting(t *testing.T) {
	d, _ := newDriver(t)
	text := func(s string) *searchv1alpha1.Value {
		return &searchv1alpha1.Value{Kind: &searchv1alpha1.Value_Text{Text: s}}
	}
	put := &searchv1alpha1.Document{Id: "a", Tenant: "t", TimeMs: 1, Fields: map[string]*searchv1alpha1.FieldValue{"label": {Values: []*searchv1alpha1.Value{text("x")}}},
		Parts: []*searchv1alpha1.Part{{Text: "word"}}}
	if _, err := d.Apply(t.Context(), connect.NewRequest(&searchv1alpha1.ApplyRequest{Scope: "s", Changes: []*searchv1alpha1.Change{{Kind: &searchv1alpha1.Change_Put{Put: put}}}})); err != nil {
		t.Fatal(err)
	}
	long := &searchv1alpha1.ValueSet{Values: []*searchv1alpha1.Value{text("x")}}
	for i := range search.MaxSet - 1 {
		long.Values = append(long.Values, text("none"+string(rune('0'+i%10))+string(rune('a'+i/10%26))+string(rune('a'+i/260))))
	}
	for _, none := range []bool{false, true} {
		q := &searchv1alpha1.Query{Scopes: []string{"s"}, Tenants: []string{"t"},
			Filters: []*searchv1alpha1.Filter{{Field: "label", None: none, Condition: &searchv1alpha1.Filter_AnyOf{AnyOf: long}}}}
		r, err := d.Search(t.Context(), connect.NewRequest(&searchv1alpha1.SearchRequest{Query: q}))
		if err != nil {
			t.Fatal(err)
		}
		if got := len(r.Msg.GetHits()); (got == 0) != none {
			t.Errorf("none %v: %d hits", none, got)
		}
	}
	for _, v := range d.PlannerSettings(t) {
		if v != "on" {
			t.Errorf("enable_sort is %q after the reads", v)
		}
	}
}
