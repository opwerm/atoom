package search

import (
	"strings"
	"unicode"

	"connectrpc.com/connect"

	"atoom.id/common/refusal"
	searchv1alpha1 "atoom.id/search/gen/atoom/search/v1alpha1"
)

// The reasons of the port's refusals: a closed list (docs/search-port.md, "Refusals").
const (
	ReasonArgument = "argument" // invalid_argument: a field that is not acceptable
	ReasonVersion  = "version"  // aborted: the cursor has moved since the feeder read it
	ReasonRule     = "rule"     // unimplemented: Erase of a driver that does not serve it
	ReasonEngine   = "engine"   // unavailable: the database failed
)

// Refuse is the refusal of a field: a path, never a value.
func Refuse(path string) *connect.Error {
	return refusal.New(connect.CodeInvalidArgument, ReasonArgument, path)
}

// Moved is the refusal of an Apply at a revision that is not the scope's.
func Moved() *connect.Error {
	return refusal.New(connect.CodeAborted, ReasonVersion, "expect_revision")
}

// CheckScope holds the scope of a write to the rules.
func CheckScope(scope string) error {
	if !nameOK(scope, MaxName) {
		return Refuse("scope")
	}
	return nil
}

// CheckApply holds an Apply to the contract and the declaration. What it accepts, a driver can write, but for the number of places, which
// needs the words.
func (s *Schema) CheckApply(r *searchv1alpha1.ApplyRequest) error {
	if err := CheckScope(r.GetScope()); err != nil {
		return err
	}
	if len(r.GetNextState()) > MaxState {
		return Refuse("next_state")
	}
	if len(r.GetChanges()) > MaxChanges {
		return Refuse("changes")
	}
	for _, c := range r.GetChanges() {
		switch k := c.GetKind().(type) {
		case *searchv1alpha1.Change_Put:
			d := k.Put
			switch {
			case !nameOK(d.GetId(), MaxName):
				return Refuse("changes.put.id")
			case !nameOK(d.GetTenant(), MaxName) || d.GetTenant() == AnyTenant:
				return Refuse("changes.put.tenant")
			case len(d.GetParts()) > MaxPlaces:
				return Refuse("changes.put.parts")
			}
			for _, p := range d.GetParts() {
				if len(p.GetName()) > MaxPartName || strings.ContainsFunc(p.GetName(), unicode.IsControl) {
					return Refuse("changes.put.parts.name")
				}
				if l := p.GetLanguage(); l != "" && !languageTag.MatchString(l) {
					return Refuse("changes.put.parts.language")
				}
			}
			if err := s.checkFields("changes.put.fields", d.GetFields()); err != nil {
				return err
			}
		case *searchv1alpha1.Change_Set:
			if !nameOK(k.Set.GetId(), MaxName) {
				return Refuse("changes.set.id")
			}
			if len(k.Set.GetFields()) == 0 {
				return Refuse("changes.set.fields")
			}
			if err := s.checkFields("changes.set.fields", k.Set.GetFields()); err != nil {
				return err
			}
		case *searchv1alpha1.Change_RemoveId:
			if !nameOK(k.RemoveId, MaxName) {
				return Refuse("changes.remove_id")
			}
		default:
			return Refuse("changes")
		}
	}
	return nil
}

// checkFields holds the fields of a document to the declaration. The refusal does not name the field: its name may be undeclared, and
// then it is a value of the caller.
func (s *Schema) checkFields(path string, fields map[string]*searchv1alpha1.FieldValue) error {
	for name, v := range fields {
		f := s.fields[name]
		if f == nil {
			return Refuse(path)
		}
		if f.GetType() == searchv1alpha1.FieldType_FIELD_TYPE_GROUP {
			if len(v.GetValues()) > 0 || len(v.GetElements()) > MaxValues {
				return Refuse(path)
			}
			for _, e := range v.GetElements() {
				if len(e.GetMembers()) == 0 {
					return Refuse(path)
				}
				for name, v := range e.GetMembers() {
					if m := Member(f, name); m == nil || !valueOK(m.GetType(), v) {
						return Refuse(path)
					}
				}
			}
			continue
		}
		if len(v.GetElements()) > 0 || len(v.GetValues()) > MaxValues || !f.GetMany() && len(v.GetValues()) > 1 {
			return Refuse(path)
		}
		for _, x := range v.GetValues() {
			if !valueOK(f.GetType(), x) {
				return Refuse(path)
			}
		}
	}
	return nil
}

func valueOK(t searchv1alpha1.FieldType, v *searchv1alpha1.Value) bool {
	switch k := v.GetKind().(type) {
	case *searchv1alpha1.Value_Text:
		return t == searchv1alpha1.FieldType_FIELD_TYPE_TEXT && len(k.Text) <= MaxText && !strings.ContainsRune(k.Text, 0)
	case *searchv1alpha1.Value_Int:
		return t == searchv1alpha1.FieldType_FIELD_TYPE_INT
	}
	return false
}

// checkQuery holds a query to the contract and the declaration. That its text has a word to look for is found out with the words.
func (s *Schema) checkQuery(q *searchv1alpha1.Query) error {
	// The grant comes first: without it nothing else is looked at.
	if n := len(q.GetScopes()); n == 0 || n > MaxGrant {
		return Refuse("query.scopes")
	}
	for _, x := range q.GetScopes() {
		if !nameOK(x, MaxName) {
			return Refuse("query.scopes")
		}
	}
	if n := len(q.GetTenants()); n == 0 || n > MaxGrant {
		return Refuse("query.tenants")
	}
	for _, x := range q.GetTenants() {
		if !nameOK(x, MaxName) || x == AnyTenant && len(q.GetTenants()) > 1 {
			return Refuse("query.tenants")
		}
	}
	if len(q.GetText()) > MaxQueryText {
		return Refuse("query.text")
	}
	if err := s.checkLanguages("query.languages", q.GetLanguages()); err != nil {
		return err
	}
	if len(q.GetFilters()) > MaxFilters {
		return Refuse("query.filters")
	}
	values := 0
	for _, f := range q.GetFilters() {
		if err := s.checkFilter(f); err != nil {
			return err
		}
		values += len(f.GetAnyOf().GetValues())
		for _, m := range f.GetElement().GetMembers() {
			values += len(m.GetAnyOf().GetValues())
		}
	}
	if values > MaxSets {
		return Refuse("query.filters")
	}
	if q.GetTimeMs() != nil && !rangeOK(q.GetTimeMs()) {
		return Refuse("query.time_ms")
	}
	return nil
}

func (s *Schema) checkLanguages(path string, tags []string) error {
	if len(tags) > MaxLanguages {
		return Refuse(path)
	}
	for _, l := range tags {
		found := false
		for _, d := range s.d.GetLanguages() {
			found = found || d == l
		}
		if !found {
			return Refuse(path)
		}
	}
	return nil
}

func (s *Schema) checkFilter(f *searchv1alpha1.Filter) error {
	d := s.fields[f.GetField()]
	if d == nil {
		return Refuse("query.filters.field")
	}
	switch k := f.GetCondition().(type) {
	case *searchv1alpha1.Filter_AnyOf:
		return checkSet("query.filters.any_of", d.GetType(), k.AnyOf)
	case *searchv1alpha1.Filter_Range:
		if d.GetType() != searchv1alpha1.FieldType_FIELD_TYPE_INT || !rangeOK(k.Range) {
			return Refuse("query.filters.range")
		}
	case *searchv1alpha1.Filter_Element:
		if n := len(k.Element.GetMembers()); d.GetType() != searchv1alpha1.FieldType_FIELD_TYPE_GROUP || n == 0 || n > MaxFilters {
			return Refuse("query.filters.element")
		}
		for _, m := range k.Element.GetMembers() {
			md := Member(d, m.GetMember())
			if md == nil {
				return Refuse("query.filters.element.members.member")
			}
			switch c := m.GetCondition().(type) {
			case *searchv1alpha1.MemberFilter_AnyOf:
				if err := checkSet("query.filters.element.members.any_of", md.GetType(), c.AnyOf); err != nil {
					return err
				}
			case *searchv1alpha1.MemberFilter_Range:
				if md.GetType() != searchv1alpha1.FieldType_FIELD_TYPE_INT || !rangeOK(c.Range) {
					return Refuse("query.filters.element.members.range")
				}
			default:
				return Refuse("query.filters.element.members")
			}
		}
	default:
		return Refuse("query.filters")
	}
	return nil
}

func checkSet(path string, t searchv1alpha1.FieldType, set *searchv1alpha1.ValueSet) error {
	if n := len(set.GetValues()); n == 0 || n > MaxSet {
		return Refuse(path)
	}
	for _, v := range set.GetValues() {
		if !valueOK(t, v) {
			return Refuse(path)
		}
	}
	return nil
}

// rangeOK says whether a range has at least one bound and holds nothing but integers.
func rangeOK(r *searchv1alpha1.Range) bool {
	for _, v := range []*searchv1alpha1.Value{r.GetAtLeast(), r.GetBelow()} {
		if v != nil && !valueOK(searchv1alpha1.FieldType_FIELD_TYPE_INT, v) {
			return false
		}
	}
	return r.GetAtLeast() != nil || r.GetBelow() != nil
}

// CheckSearch holds a Search to the contract and the declaration.
func (s *Schema) CheckSearch(r *searchv1alpha1.SearchRequest) error {
	if err := s.checkQuery(r.GetQuery()); err != nil {
		return err
	}
	if r.GetPageSize() < 0 {
		return Refuse("page_size")
	}
	if _, ok := searchv1alpha1.Order_name[int32(r.GetOrder())]; !ok {
		return Refuse("order")
	}
	return nil
}

// CheckFacets holds a Facets to the contract and the declaration.
func (s *Schema) CheckFacets(r *searchv1alpha1.FacetsRequest) error {
	if err := s.checkQuery(r.GetQuery()); err != nil {
		return err
	}
	if len(r.GetFields()) > MaxFacets {
		return Refuse("fields")
	}
	for _, f := range r.GetFields() {
		d := s.fields[f.GetField()]
		switch {
		case d == nil:
			return Refuse("fields.field")
		case d.GetType() == searchv1alpha1.FieldType_FIELD_TYPE_GROUP:
			if d = Member(d, f.GetMember()); d == nil {
				return Refuse("fields.member")
			}
		case f.GetMember() != "":
			return Refuse("fields.member")
		}
		if !d.GetFacet() {
			return Refuse("fields.field")
		}
	}
	if r.GetLimit() < 0 {
		return Refuse("limit")
	}
	return nil
}

// CheckMark holds a Mark to the contract and the declaration.
func (s *Schema) CheckMark(r *searchv1alpha1.MarkRequest) error {
	if len(r.GetQuery()) > MaxQueryText {
		return Refuse("query")
	}
	if err := s.checkLanguages("languages", r.GetLanguages()); err != nil {
		return err
	}
	if len(r.GetText()) > MaxMarkText {
		return Refuse("text")
	}
	if l := r.GetLanguage(); l != "" && !languageTag.MatchString(l) {
		return Refuse("language")
	}
	if n := r.GetPart(); n != "" && !nameOK(n, MaxPartName) {
		return Refuse("part")
	}
	return nil
}
