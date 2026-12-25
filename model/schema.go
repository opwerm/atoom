package model

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
)

// MaxNullable is the most properties of a schema that may also be null.
const MaxNullable = 16

// Schema is a schema of the port: the small part of JSON Schema that works with every driver. The types are object, array, string,
// integer, number, boolean and null; a type may be one of them or a pair of one of them and null. The keywords are type, enum, const,
// properties, required, items, description and additionalProperties. Every object has additionalProperties false and lists all its
// properties in required. Every schema has a type, an enum or a const.
type Schema struct {
	root *node
	text string // the schema as the host wrote it, without space
}

type node struct {
	types      []string // empty: any
	enum       []value  // nil: any
	constant   value
	isConstant bool
	props      []string
	sub        []*node // of props
	items      *node
}

// ErrSchema says that a schema is not one of the port. It holds nothing of the schema.
var ErrSchema = errors.New("model: not a schema of the port")

// ParseSchema reads a schema of the port, or returns [ErrSchema].
func ParseSchema(s string) (*Schema, error) {
	v, err := parseJSON(s)
	if err != nil {
		return nil, ErrSchema
	}
	nullable := 0
	root, err := parseNode(v, &nullable)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	if json.Compact(&b, []byte(s)) != nil {
		return nil, ErrSchema
	}
	return &Schema{root: root, text: b.String()}, nil
}

// JSON is the schema to hand to a service: as the host wrote it, without space, its members in their order.
func (s *Schema) JSON() json.RawMessage { return json.RawMessage(s.text) }

var typeNames = []string{"object", "array", "string", "integer", "number", "boolean", "null"}

var keywords = []string{"type", "enum", "const", "properties", "required", "items", "description", "additionalProperties"}

func scalar(v value) bool {
	switch v.(type) {
	case string, json.Number, bool, nil:
		return true
	}
	return false
}

func parseNode(v value, nullable *int) (*node, error) {
	o, ok := v.(object)
	if !ok {
		return nil, ErrSchema
	}
	for _, name := range o.names {
		if !slices.Contains(keywords, name) {
			return nil, ErrSchema
		}
	}
	n := &node{}
	if t, ok := o.get("type"); ok {
		list, isList := t.([]value)
		if !isList {
			list = []value{t}
		}
		for _, e := range list {
			name, ok := e.(string)
			if !ok || !slices.Contains(typeNames, name) || slices.Contains(n.types, name) {
				return nil, ErrSchema
			}
			n.types = append(n.types, name)
		}
		if isList && (len(n.types) != 2 || !slices.Contains(n.types, "null")) {
			return nil, ErrSchema
		}
	}
	if e, ok := o.get("enum"); ok {
		list, ok := e.([]value)
		if !ok || len(list) == 0 || !slices.ContainsFunc(list, scalar) {
			return nil, ErrSchema
		}
		for _, x := range list {
			if !scalar(x) {
				return nil, ErrSchema
			}
		}
		n.enum = list
	}
	if c, ok := o.get("const"); ok {
		if !scalar(c) {
			return nil, ErrSchema
		}
		n.constant, n.isConstant = c, true
	}
	if len(n.types) == 0 && n.enum == nil && !n.isConstant {
		return nil, ErrSchema
	}
	if d, ok := o.get("description"); ok {
		if _, ok := d.(string); !ok {
			return nil, ErrSchema
		}
	}
	props, hasProps := o.get("properties")
	required, hasRequired := o.get("required")
	extra, hasExtra := o.get("additionalProperties")
	if slices.Contains(n.types, "object") {
		p, ok := props.(object)
		list, listOK := required.([]value)
		if !hasProps || !ok || !hasRequired || !listOK || !hasExtra || extra != false || len(list) != len(p.names) {
			return nil, ErrSchema
		}
		named := map[string]bool{}
		for _, e := range list {
			name, ok := e.(string)
			if _, known := p.get(name); !ok || !known || named[name] {
				return nil, ErrSchema
			}
			named[name] = true
		}
		for i, name := range p.names {
			sub, err := parseNode(p.values[i], nullable)
			if err != nil {
				return nil, err
			}
			if slices.Contains(sub.types, "null") {
				if *nullable++; *nullable > MaxNullable {
					return nil, ErrSchema
				}
			}
			n.props, n.sub = append(n.props, name), append(n.sub, sub)
		}
	} else if hasProps || hasRequired || hasExtra {
		return nil, ErrSchema
	}
	items, hasItems := o.get("items")
	if slices.Contains(n.types, "array") != hasItems {
		return nil, ErrSchema
	}
	if hasItems {
		sub, err := parseNode(items, nullable)
		if err != nil {
			return nil, err
		}
		n.items = sub
	}
	return n, nil
}

// integer says whether a number has no fraction, as JSON Schema takes it: 1.0 and 1e3 are integers. It is judged on the digits,
// because floating point rounds a small fraction away. A number that floating point cannot hold at all is none.
func integer(n json.Number) bool {
	s := n.String()
	if !strings.ContainsAny(s, ".eE") {
		return true
	}
	if _, err := strconv.ParseFloat(s, 64); err != nil {
		return false
	}
	mantissa, exponent := s, ""
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		mantissa, exponent = s[:i], s[i+1:]
	}
	whole, fraction, _ := strings.Cut(strings.TrimPrefix(mantissa, "-"), ".")
	digits := whole + fraction
	significant := strings.TrimRight(digits, "0")
	if significant == "" {
		return true // zero, whatever its exponent
	}
	e := 0
	if exponent != "" {
		var err error
		if e, err = strconv.Atoi(exponent); err != nil {
			return false // beyond an int: the number is as good as zero and is not
		}
	}
	// The digits after the point once the exponent moved it, without the zeros at the end.
	return e >= len(fraction)-(len(digits)-len(significant))
}

func isType(v value, name string) bool {
	switch v := v.(type) {
	case object:
		return name == "object"
	case []value:
		return name == "array"
	case string:
		return name == "string"
	case bool:
		return name == "boolean"
	case json.Number:
		return name == "number" || name == "integer" && integer(v)
	case nil:
		return name == "null"
	}
	return false
}

// equal compares two scalars. Whole numbers written without a point or an exponent are compared digit by digit, others as floating
// point numbers.
func equal(a, b value) bool {
	x, ok := a.(json.Number)
	if !ok {
		return scalar(a) && a == b
	}
	y, ok := b.(json.Number)
	if !ok {
		return false
	}
	if x == y {
		return true
	}
	if !strings.ContainsAny(x.String()+y.String(), ".eE") {
		return false
	}
	f, err1 := strconv.ParseFloat(x.String(), 64)
	g, err2 := strconv.ParseFloat(y.String(), 64)
	return err1 == nil && err2 == nil && f == g
}

func (n *node) fits(v value) bool {
	if len(n.types) > 0 && !slices.ContainsFunc(n.types, func(t string) bool { return isType(v, t) }) {
		return false
	}
	if n.enum != nil && !slices.ContainsFunc(n.enum, func(e value) bool { return equal(e, v) }) {
		return false
	}
	if n.isConstant && !equal(n.constant, v) {
		return false
	}
	switch v := v.(type) {
	case object:
		if len(n.types) == 0 || len(v.names) != len(n.props) {
			return false
		}
		for i, name := range n.props {
			x, ok := v.get(name)
			if !ok || !n.sub[i].fits(x) {
				return false
			}
		}
	case []value:
		if n.items == nil {
			return false
		}
		for _, x := range v {
			if !n.items.fits(x) {
				return false
			}
		}
	}
	return true
}
