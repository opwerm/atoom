package model

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
)

// value is one JSON value with the order of its members kept. It is string, json.Number, bool, nil, []value or object.
type value = any

type object struct {
	names  []string
	values []value
}

func (o object) get(name string) (value, bool) {
	for i, n := range o.names {
		if n == name {
			return o.values[i], true
		}
	}
	return nil, false
}

// maxDepth is how deep a schema or an answer may nest, and maxValues how many values it may hold: a short text can hold millions of
// empty ones, each of which takes many times its bytes.
const (
	maxDepth  = 32
	maxValues = 1 << 16
)

var errJSON = errors.New("not one JSON value")

// parseJSON reads exactly one JSON value, refuses a member named twice, more than maxDepth levels and more than maxValues values. Its error holds nothing of
// the input.
func parseJSON(s string) (value, error) {
	d := json.NewDecoder(bytes.NewReader([]byte(s)))
	d.UseNumber()
	left := maxValues
	v, err := readValue(d, 0, &left)
	if err != nil {
		return nil, errJSON
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, errJSON
	}
	return v, nil
}

func readValue(d *json.Decoder, depth int, left *int) (value, error) {
	*left--
	t, err := d.Token()
	if err != nil || *left < 0 {
		return nil, errJSON
	}
	delim, ok := t.(json.Delim)
	if !ok {
		return t, nil
	}
	if depth >= maxDepth {
		return nil, errJSON
	}
	switch delim {
	case '[':
		list := []value{}
		for d.More() {
			v, err := readValue(d, depth+1, left)
			if err != nil {
				return nil, err
			}
			list = append(list, v)
		}
		_, err = d.Token()
		return list, err
	case '{':
		var o object
		seen := map[string]bool{}
		for d.More() {
			k, err := d.Token()
			name, ok := k.(string)
			if err != nil || !ok || seen[name] {
				return nil, errJSON
			}
			seen[name] = true
			v, err := readValue(d, depth+1, left)
			if err != nil {
				return nil, err
			}
			o.names, o.values = append(o.names, name), append(o.values, v)
		}
		_, err = d.Token()
		return o, err
	}
	return nil, errJSON
}

// cleanValue applies Clean to every string and name. It fails when two names become one.
func cleanValue(v value) (value, error) {
	switch v := v.(type) {
	case string:
		return Clean(v), nil
	case []value:
		for i := range v {
			c, err := cleanValue(v[i])
			if err != nil {
				return nil, err
			}
			v[i] = c
		}
	case object:
		seen := map[string]bool{}
		for i := range v.names {
			v.names[i] = Clean(v.names[i])
			if seen[v.names[i]] {
				return nil, errJSON
			}
			seen[v.names[i]] = true
			c, err := cleanValue(v.values[i])
			if err != nil {
				return nil, err
			}
			v.values[i] = c
		}
	}
	return v, nil
}

// writeValue writes v as compact JSON.
func writeValue(b *bytes.Buffer, v value) {
	switch v := v.(type) {
	case []value:
		b.WriteByte('[')
		for i, e := range v {
			if i > 0 {
				b.WriteByte(',')
			}
			writeValue(b, e)
		}
		b.WriteByte(']')
	case object:
		b.WriteByte('{')
		for i, e := range v.values {
			if i > 0 {
				b.WriteByte(',')
			}
			writeValue(b, v.names[i])
			b.WriteByte(':')
			writeValue(b, e)
		}
		b.WriteByte('}')
	default:
		// A string, a number, a bool or null: none of them fails to encode.
		enc := json.NewEncoder(b)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(v)
		b.Truncate(b.Len() - 1) // the line feed of Encode
	}
}
