package search

import (
	"math"
	"strings"
	"unicode"

	searchv1alpha1 "atoom.id/search/gen/atoom/search/v1alpha1"
)

// The limits of the vectors beside the search (docs/search-port.md, "Vectors").
const (
	MaxSpaceName     = 256    // bytes of a space's name
	MaxSpaces        = 16     // spaces and kinds of one search
	MaxDimensions    = 16_000 // numbers of a vector
	MaxPartVectors   = 1000   // vectors of a document in one space
	MaxVectorChanges = 1000   // documents of a PutVectors
	MaxStamp         = 64     // bytes of a stamp
	MaxNearest       = 200    // documents of a Nearest
	DefaultNearest   = 10
	MaxPending       = 1000 // documents of a Pending
	DefaultPending   = 100
)

// CheckSpace holds a space of vectors to the rules.
func CheckSpace(s *searchv1alpha1.VectorSpace) error {
	if !nameOK(s.GetName(), MaxSpaceName) {
		return Refuse("space.name")
	}
	switch s.GetKind() {
	case searchv1alpha1.VectorKind_VECTOR_KIND_TEXT, searchv1alpha1.VectorKind_VECTOR_KIND_PICTURE:
		return nil
	}
	return Refuse("space.kind")
}

// CheckPending holds a Pending to the contract.
func CheckPending(r *searchv1alpha1.PendingRequest) error {
	if err := CheckScope(r.GetScope()); err != nil {
		return err
	}
	if err := CheckSpace(r.GetSpace()); err != nil {
		return err
	}
	if a := r.GetAfterId(); a != "" && !nameOK(a, MaxName) {
		return Refuse("after_id")
	}
	if r.GetLimit() < 0 {
		return Refuse("limit")
	}
	return nil
}

// CheckPutVectors holds a PutVectors to the contract. That the vectors are as long as those of their space is found out with the data.
func CheckPutVectors(r *searchv1alpha1.PutVectorsRequest) error {
	if err := CheckScope(r.GetScope()); err != nil {
		return err
	}
	if err := CheckSpace(r.GetSpace()); err != nil {
		return err
	}
	if len(r.GetDocuments()) > MaxVectorChanges {
		return Refuse("documents")
	}
	seen := map[string]bool{}
	dimensions := 0
	for _, d := range r.GetDocuments() {
		switch {
		case !nameOK(d.GetId(), MaxName) || seen[d.GetId()]:
			return Refuse("documents.id")
		case len(d.GetStamp()) == 0 || len(d.GetStamp()) > MaxStamp:
			return Refuse("documents.stamp")
		case len(d.GetVectors()) > MaxPartVectors:
			return Refuse("documents.vectors")
		}
		seen[d.GetId()] = true
		for _, v := range d.GetVectors() {
			if len(v.GetName()) > MaxPartName || strings.ContainsFunc(v.GetName(), unicode.IsControl) {
				return Refuse("documents.vectors.name")
			}
			if dimensions == 0 {
				dimensions = len(v.GetValues())
			}
			if len(v.GetValues()) != dimensions || !vectorOK(v.GetValues()) {
				return Refuse("documents.vectors.values")
			}
		}
	}
	return nil
}

// vectorOK says whether a vector has a length that is allowed, finite numbers, and a direction.
func vectorOK(v []float32) bool {
	if len(v) == 0 || len(v) > MaxDimensions {
		return false
	}
	some := false
	for _, x := range v {
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
			return false
		}
		some = some || x != 0
	}
	return some
}

// CheckNearest holds a Nearest to the contract and the declaration: the grant and the filters are those of a word search.
func (s *Schema) CheckNearest(r *searchv1alpha1.NearestRequest) error {
	if err := s.checkQuery(r.GetQuery()); err != nil {
		return err
	}
	// Words have no say here: a host that wants both asks twice and joins the lists (Fuse).
	if r.GetQuery().GetText() != "" {
		return Refuse("query.text")
	}
	if len(r.GetQuery().GetLanguages()) > 0 {
		return Refuse("query.languages")
	}
	if err := CheckSpace(r.GetSpace()); err != nil {
		return err
	}
	if !vectorOK(r.GetVector()) {
		return Refuse("vector")
	}
	if r.GetLimit() < 0 {
		return Refuse("limit")
	}
	return nil
}
