package conformance_test

import (
	"testing"

	"atoom.id/search"
	"atoom.id/search/conformance"
	"atoom.id/search/conformance/model"
)

func newModel(t *testing.T) *model.Model {
	t.Helper()
	schema, err := search.ParseDeclaration(conformance.Declaration())
	if err != nil {
		t.Fatal(err)
	}
	m, err := model.New(schema, "")
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// The model itself, served as a driver: it holds to what the cases say on their own.
func TestTheModelPasses(t *testing.T) {
	m := newModel(t)
	wp, w := m.WriteHandler()
	rp, r := m.ReadHandler()
	c, stop := conformance.InProcess(wp, w, rp, r)
	defer stop()
	for _, r := range conformance.Run(t.Context(), c, conformance.Options{Queries: 300}) {
		t.Run(r.Name, func(t *testing.T) {
			t.Log(r.Note)
			if r.Err != nil {
				t.Error(r.Err)
			}
		})
	}
}
