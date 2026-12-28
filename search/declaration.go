package search

import (
	"cmp"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	searchv1alpha1 "atoom.id/search/gen/atoom/search/v1alpha1"
)

// The limits of the contract (docs/search-port.md, "Limits").
const (
	MaxFields     = 32       // the declared fields
	MaxMembers    = 8        // the members of a group
	MaxLanguages  = 32       // the declared languages
	MaxName       = 512      // bytes of a scope, a tenant and an id
	MaxPartName   = 128      // bytes of a part's name
	MaxExactParts = 32       // the declared names of parts whose words are found as written only
	MaxText       = 1024     // bytes of a text value
	MaxValues     = 1000     // values of a field, elements of a group
	MaxChanges    = 1000     // changes of an Apply
	MaxState      = 64 << 10 // bytes of a cursor's state
	MaxPlaces     = 1 << 16  // places of a document
	MaxGrant      = 100      // scopes of a query, and tenants of a query
	MaxFilters    = 16       // filters of a query, and conditions on one element
	MaxSet        = 2000     // values of a filter
	MaxSets       = 25_600   // values of all filters of a query together: a database takes only so many in one statement
	MaxQueryText  = 1024     // bytes of the words of a query
	MaxQueryWords = 64       // words of a query
	MaxFacets     = 32       // fields of a Facets
	MaxMarkText   = 1 << 20  // bytes of a text to mark
	PlaceBytes    = 500_000  // bytes of the words of a place, as written, and of their different base forms, with WordBytes more for each
	WordBytes     = 10       // what a word or a base form counts besides its own bytes: what a database keeps with it
	AnyTenant     = "*"      // the tenant of a query that means every tenant

	// MaxRanked is the most documents that ORDER_BEST_MATCH ranks, the newest that match: a bound on the work for a very common word.
	MaxRanked = 10_000

	// The words beside a place: those of the names of the document and of the other places of its text.
	DefaultBesideNames = 2000     // words of the names, when the declaration names no number
	DefaultBesideText  = 8000     // words of the other places of a text, when the declaration names no number
	MaxBeside          = 100_000  // the largest number a declaration may name
	BesideBytes        = 64 << 20 // bytes of the words beside all places of one document, counted as PlaceBytes are

	// RequestBytes bounds how long one Apply of several documents holds a database's writer. It counts what is written of them: of
	// each place PlaceCount, and each word as written, each different base form of its words once, and the words beside it, each with
	// WordBytes more; and of each value of a field ValueCount and the bytes of its text. An Apply of one document is not held to it.
	RequestBytes = 64 << 20
	PlaceCount   = 256 // what a place counts against RequestBytes besides its words: its rows take time however few its words
	ValueCount   = 128 // what a value of a field counts against RequestBytes besides its text: a row and its place in the indexes
)

// fixed are the names of what every document has, which no declared field may take.
var fixed = []string{"scope", "id", "tenant", "time_ms", "fields", "parts", "text"}

var (
	fieldName   = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	languageTag = regexp.MustCompile(`^[a-z]{2,3}(-[A-Za-z0-9]{2,8}){0,4}$`)
	digestText  = regexp.MustCompile(`^[0-9a-f]{96}$`)
)

// ErrDeclaration matches every *DeclarationError with errors.Is.
var ErrDeclaration = errors.New("search: the declaration is refused")

// DeclarationError is a declaration that is refused: every problem, each naming the field at fault.
type DeclarationError struct {
	Problems []string
}

func (e *DeclarationError) Error() string {
	return "the search declaration is refused: " + strings.Join(e.Problems, "; ")
}

// Is makes errors.Is(err, ErrDeclaration) true for a *DeclarationError.
func (e *DeclarationError) Is(target error) bool { return target == ErrDeclaration }

// ParseDeclaration reads the JSON form of a declaration (the proto JSON mapping of atoom.search.v1alpha1.Declaration, the file of a thin
// main's --declaration) and checks it.
func ParseDeclaration(b []byte) (*Schema, error) {
	d := &searchv1alpha1.Declaration{}
	if err := protojson.Unmarshal(b, d); err != nil {
		return nil, &DeclarationError{Problems: []string{"file: not the JSON of a declaration"}}
	}
	return NewSchema(d)
}

// Schema is a declaration that was checked. It does not change.
type Schema struct {
	d      *searchv1alpha1.Declaration
	fields map[string]*searchv1alpha1.FieldDeclaration
}

// NewSchema holds a declaration to the rules of the port and keeps a copy of it.
func NewSchema(d *searchv1alpha1.Declaration) (*Schema, error) {
	if d == nil {
		return nil, &DeclarationError{Problems: []string{"declaration: none"}}
	}
	d = proto.CloneOf(d)
	var p []string
	if len(d.GetFields()) > MaxFields {
		p = append(p, fmt.Sprintf("fields: at most %d", MaxFields))
	}
	s := &Schema{d: d, fields: map[string]*searchv1alpha1.FieldDeclaration{}}
	for i, f := range d.GetFields() {
		at := fmt.Sprintf("fields[%d]", i)
		switch _, twice := s.fields[f.GetName()]; {
		case !fieldName.MatchString(f.GetName()):
			p = append(p, at+".name: [a-z][a-z0-9_]{0,31}")
		case slices.Contains(fixed, f.GetName()):
			p = append(p, at+".name: the name of something every document has")
		case twice:
			p = append(p, at+".name: declared twice")
		default:
			s.fields[f.GetName()] = f
		}
		p = append(p, checkField(at, f)...)
	}
	if n := len(d.GetLanguages()); n == 0 || n > MaxLanguages {
		p = append(p, fmt.Sprintf("languages: from 1 to %d", MaxLanguages))
	}
	for i, l := range d.GetLanguages() {
		if !languageTag.MatchString(l) {
			p = append(p, fmt.Sprintf("languages[%d]: a BCP 47 tag, such as nl", i))
		} else if slices.Index(d.GetLanguages(), l) != i {
			p = append(p, fmt.Sprintf("languages[%d]: declared twice", i))
		}
	}
	if w := d.GetWordLists(); w != "" && !digestText.MatchString(w) {
		p = append(p, "word_lists: a SHA-384 in lower-case hex, or empty")
	}
	if len(d.GetExactParts()) > MaxExactParts {
		p = append(p, fmt.Sprintf("exact_parts: at most %d", MaxExactParts))
	}
	for i, n := range d.GetExactParts() {
		if !nameOK(n, MaxPartName) {
			p = append(p, fmt.Sprintf("exact_parts[%d]: the name of a part, from 1 to %d bytes", i, MaxPartName))
		} else if slices.Index(d.GetExactParts(), n) != i {
			p = append(p, fmt.Sprintf("exact_parts[%d]: declared twice", i))
		}
	}
	if n := d.GetBesideNames(); n < 0 || n > MaxBeside {
		p = append(p, fmt.Sprintf("beside_names: from 0 to %d", MaxBeside))
	}
	if n := d.GetBesideText(); n < 0 || n > MaxBeside {
		p = append(p, fmt.Sprintf("beside_text: from 0 to %d", MaxBeside))
	}
	if len(p) > 0 {
		return nil, &DeclarationError{Problems: p}
	}
	return s, nil
}

func checkField(at string, f *searchv1alpha1.FieldDeclaration) (p []string) {
	switch f.GetType() {
	case searchv1alpha1.FieldType_FIELD_TYPE_TEXT, searchv1alpha1.FieldType_FIELD_TYPE_INT:
		if len(f.GetMembers()) > 0 {
			p = append(p, at+".members: only a group has members")
		}
		return p
	case searchv1alpha1.FieldType_FIELD_TYPE_GROUP:
	default:
		return []string{at + ".type: FIELD_TYPE_TEXT, FIELD_TYPE_INT or FIELD_TYPE_GROUP"}
	}
	if f.GetMany() {
		p = append(p, at+".many: a group always has several elements")
	}
	if f.GetFacet() {
		p = append(p, at+".facet: a member of a group is counted, not the group")
	}
	if n := len(f.GetMembers()); n == 0 || n > MaxMembers {
		p = append(p, fmt.Sprintf("%s.members: from 1 to %d", at, MaxMembers))
	}
	var names []string
	for i, m := range f.GetMembers() {
		at := fmt.Sprintf("%s.members[%d]", at, i)
		switch {
		case !fieldName.MatchString(m.GetName()):
			p = append(p, at+".name: [a-z][a-z0-9_]{0,31}")
		case slices.Contains(names, m.GetName()):
			p = append(p, at+".name: declared twice")
		}
		names = append(names, m.GetName())
		if t := m.GetType(); t != searchv1alpha1.FieldType_FIELD_TYPE_TEXT && t != searchv1alpha1.FieldType_FIELD_TYPE_INT {
			p = append(p, at+".type: FIELD_TYPE_TEXT or FIELD_TYPE_INT")
		}
		if m.GetMany() {
			p = append(p, at+".many: a member has one value")
		}
		if len(m.GetMembers()) > 0 {
			p = append(p, at+".members: a group has no group inside")
		}
	}
	return p
}

// Fields are the declared fields, in the order of the declaration. The caller does not change them.
func (s *Schema) Fields() []*searchv1alpha1.FieldDeclaration { return s.d.GetFields() }

// Languages are the declared languages, in the order of the declaration.
func (s *Schema) Languages() []string { return slices.Clone(s.d.GetLanguages()) }

// WordLists is the digest of the word lists the declaration names, or empty.
func (s *Schema) WordLists() string { return s.d.GetWordLists() }

// ExactPart says whether the words of the parts of a name are found as written only.
func (s *Schema) ExactPart(name string) bool { return slices.Contains(s.d.GetExactParts(), name) }

// BesideNames is the most words of the names kept beside one place.
func (s *Schema) BesideNames() int { return cmp.Or(int(s.d.GetBesideNames()), DefaultBesideNames) }

// BesideText is the most words of the other places of a text kept beside one place.
func (s *Schema) BesideText() int { return cmp.Or(int(s.d.GetBesideText()), DefaultBesideText) }

// Field is the declared field of a name, or nil.
func (s *Schema) Field(name string) *searchv1alpha1.FieldDeclaration { return s.fields[name] }

// Member is the declared member of a group, or nil.
func Member(group *searchv1alpha1.FieldDeclaration, name string) *searchv1alpha1.FieldDeclaration {
	for _, m := range group.GetMembers() {
		if m.GetName() == name {
			return m
		}
	}
	return nil
}

// Canonical is a text that two declarations share exactly when they mean the same: the order of the fields, of the members, of
// the languages and of the exact parts does not count. A driver puts it into the digest of its build.
func (s *Schema) Canonical() string {
	var lines []string
	line := func(kind, name string, f *searchv1alpha1.FieldDeclaration) {
		lines = append(lines, strings.Join([]string{kind, name, f.GetType().String(), "many=" + strconv.FormatBool(f.GetMany()),
			"facet=" + strconv.FormatBool(f.GetFacet())}, " "))
	}
	for _, f := range s.d.GetFields() {
		line("field", f.GetName(), f)
		for _, m := range f.GetMembers() {
			line("member", f.GetName()+"."+m.GetName(), m)
		}
	}
	for _, l := range s.d.GetLanguages() {
		lines = append(lines, "language "+l)
	}
	for _, n := range s.d.GetExactParts() {
		lines = append(lines, "exact_part "+strconv.Quote(n))
	}
	lines = append(lines, "beside_names "+strconv.Itoa(s.BesideNames()), "beside_text "+strconv.Itoa(s.BesideText()))
	slices.Sort(lines)
	return strings.Join(append(lines, "word_lists "+s.d.GetWordLists()), "\n")
}

func nameOK(n string, most int) bool {
	return n != "" && len(n) <= most && !strings.ContainsFunc(n, unicode.IsControl)
}
