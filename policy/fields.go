package policy

import (
	"slices"

	"github.com/cedar-policy/cedar-go/types"
	xast "github.com/cedar-policy/cedar-go/x/exp/ast"
	"github.com/cedar-policy/cedar-go/x/exp/schema"
	"github.com/cedar-policy/cedar-go/x/exp/schema/resolved"
)

// resolveSchema parses a schema in the Cedar schema syntax. Its error is a *Fault of ClassSchema.
func resolveSchema(text string) (*resolved.Schema, error) {
	var sc schema.Schema
	if err := sc.UnmarshalCedar([]byte(text)); err != nil {
		return nil, fault(ClassSchema, "", "the schema does not parse")
	}
	res, err := sc.Resolve()
	if err != nil {
		return nil, fault(ClassSchema, "", "the schema does not resolve")
	}
	return res, nil
}

// unprovided says what a policy reads, or tests with `has`, that no request of the schema can have, or "".
//
// Strict validation does not find all of it: `context has extra` is only false when no `extra` is declared, and what stands behind an
// `&&` after it is not looked at. So a `forbid` on such a field would load and forbid nothing.
//
// A field counts as provided when one of the requests that the head of the policy names can have it: its principal and resource types and
// its actions. A condition such as `principal is User` does not narrow that. A tag is refused always: its name is a value, so a name
// that the program never sets cannot be found when the policy loads.
func unprovided(p *xast.Policy, s *resolved.Schema) string {
	r := reach(p, s)
	if len(r.of) == 0 {
		return "" // The policy is for no request at all, and strict validation says so.
	}
	var found string
	for _, c := range p.Conditions {
		xast.Inspect(xast.NewNode(c.Body), func(n xast.IsNode) bool {
			if found != "" {
				return false
			}
			var op xast.StrOpNode
			switch t := n.(type) {
			case xast.NodeTypeAccess:
				op = t.StrOpNode
			case xast.NodeTypeHas:
				op = t.StrOpNode
			case xast.NodeTypeGetTag, xast.NodeTypeHasTag:
				found = "a tag"
				return false
			default:
				return true
			}
			if _, ok := r.field(op); !ok {
				found = pathOf(op)
			}
			return found == ""
		})
	}
	return found
}

// requests are the types a policy can meet, by the variable: an entity type of principal and resource, a record of context.
type requests struct {
	schema *resolved.Schema
	of     map[types.String][]resolved.IsType
}

// reach finds the requests that the head of p names.
func reach(p *xast.Policy, s *resolved.Schema) requests {
	r := requests{schema: s, of: map[types.String][]resolved.IsType{}}
	for uid, a := range s.Actions {
		if a.AppliesTo == nil || !actionIn(p.Action, uid, s) {
			continue
		}
		principals, resources := named(p.Principal, a.AppliesTo.Principals), named(p.Resource, a.AppliesTo.Resources)
		if len(principals) == 0 || len(resources) == 0 {
			continue
		}
		r.of["principal"] = append(r.of["principal"], principals...)
		r.of["resource"] = append(r.of["resource"], resources...)
		r.of["context"] = append(r.of["context"], a.AppliesTo.Context)
	}
	return r
}

// named are the types of all that the scope of a principal or a resource leaves. `in` names a group and no type, so it leaves them all.
func named(scope xast.IsScopeNode, all []types.EntityType) []resolved.IsType {
	var only types.EntityType
	switch sc := scope.(type) {
	case xast.ScopeTypeEq:
		only = sc.Entity.Type
	case xast.ScopeTypeIs:
		only = sc.Type
	case xast.ScopeTypeIsIn:
		only = sc.Type
	}
	var out []resolved.IsType
	for _, t := range all {
		if only == "" || t == only {
			out = append(out, resolved.EntityType(t))
		}
	}
	return out
}

// actionIn says whether the scope of an action holds for uid, itself or by one of its groups.
func actionIn(scope xast.IsActionScopeNode, uid types.EntityUID, s *resolved.Schema) bool {
	var groups []types.EntityUID
	switch sc := scope.(type) {
	case xast.ScopeTypeEq:
		return uid == sc.Entity
	case xast.ScopeTypeIn:
		groups = []types.EntityUID{sc.Entity}
	case xast.ScopeTypeInSet:
		groups = sc.Entities
	default:
		return true
	}
	if slices.Contains(groups, uid) {
		return true
	}
	// The schema was resolved, so the groups of its actions have no cycle.
	for parent := range s.Actions[uid].Entity.Parents.All() {
		if actionIn(xast.ScopeTypeInSet{Entities: groups}, parent, s) {
			return true
		}
	}
	return false
}

// field are the types that a field has in the requests that have it, and whether there is one.
func (r requests) field(op xast.StrOpNode) ([]resolved.IsType, bool) {
	var on []resolved.IsType
	switch t := op.Arg.(type) {
	case xast.NodeTypeVariable:
		on = r.of[t.Name]
	case xast.NodeTypeAccess:
		on, _ = r.field(t.StrOpNode)
	}
	var out []resolved.IsType
	for _, t := range on {
		var shape resolved.RecordType
		switch t := t.(type) {
		case resolved.RecordType:
			shape = t
		case resolved.EntityType:
			shape = r.schema.Entities[types.EntityType(t)].Shape
		}
		if a, ok := shape[op.Value]; ok {
			out = append(out, a.Type)
		}
	}
	return out, len(out) > 0
}

// pathOf is a field as the policy writes it.
func pathOf(op xast.StrOpNode) string {
	switch t := op.Arg.(type) {
	case xast.NodeTypeVariable:
		return string(t.Name) + "." + string(op.Value)
	case xast.NodeTypeAccess:
		return pathOf(t.StrOpNode) + "." + string(op.Value)
	}
	return "the field " + string(op.Value) + " of something other than principal, resource or context"
}
