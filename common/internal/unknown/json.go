package unknown

import (
	"bytes"
	"encoding/json"
	"errors"
	"strconv"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

// Found marks m with the place of the first name in data that m does not declare. data is JSON that protojson reads as m when it
// drops what it does not know, and refuses when it does not: so a name is there. When this search does not find it, the request is
// refused all the same, with no place.
func Found(data []byte, m proto.Message) {
	s := jsonSearch{dec: json.NewDecoder(bytes.NewReader(data))}
	s.dec.UseNumber()
	w, _ := s.message(m.ProtoReflect().Descriptor(), 0)
	place := ""
	if w != nil {
		place = w.String()
	}
	r := m.ProtoReflect()
	r.SetUnknown(mark(markFound, place))
}

// jsonSearch reads JSON token by token beside a descriptor, and stops at the first name that is not declared: nothing is built of
// what it reads, so a request of many names costs no more than reading up to the first of them.
type jsonSearch struct{ dec *json.Decoder }

var errShape = errors.New("not the shape of the message")

// open reads the start of an object or a list. A null, which protojson takes for a field that is left out, is not one.
func (s jsonSearch) open(want json.Delim) (bool, error) {
	t, err := s.dec.Token()
	switch {
	case err != nil:
		return false, err
	case t == nil:
		return false, nil
	case t != want:
		return false, errShape
	}
	return true, nil
}

// skip reads one value, whatever it is.
func (s jsonSearch) skip() error {
	depth := 0
	for {
		t, err := s.dec.Token()
		if err != nil {
			return err
		}
		switch t {
		case json.Delim('{'), json.Delim('['):
			depth++
		case json.Delim('}'), json.Delim(']'):
			depth--
		}
		if depth <= 0 {
			return nil
		}
	}
}

// ownJSON are the well-known types that protojson reads in a form of their own, in which every name is data.
var ownJSON = map[protoreflect.FullName]bool{
	"google.protobuf.BoolValue": true, "google.protobuf.BytesValue": true, "google.protobuf.DoubleValue": true,
	"google.protobuf.Duration": true, "google.protobuf.FieldMask": true, "google.protobuf.FloatValue": true,
	"google.protobuf.Int32Value": true, "google.protobuf.Int64Value": true, "google.protobuf.ListValue": true,
	"google.protobuf.StringValue": true, "google.protobuf.Struct": true, "google.protobuf.Timestamp": true,
	"google.protobuf.UInt32Value": true, "google.protobuf.UInt64Value": true, "google.protobuf.Value": true,
}

// message reads one value that is a message of md.
func (s jsonSearch) message(md protoreflect.MessageDescriptor, anys int) (*where, error) {
	switch {
	case md.FullName() == anyName:
		return s.any(anys)
	case ownJSON[md.FullName()]:
		return nil, s.skip()
	}
	ok, err := s.open('{')
	if !ok {
		return nil, err
	}
	return s.members(md, anys, false)
}

// members reads the members of an object that is a message of md, whose "{" is read. inAny is an object that also holds "@type".
func (s jsonSearch) members(md protoreflect.MessageDescriptor, anys int, inAny bool) (*where, error) {
	for s.dec.More() {
		t, err := s.dec.Token()
		if err != nil {
			return nil, err
		}
		name, ok := t.(string)
		if !ok {
			return nil, errShape
		}
		if inAny && name == "@type" {
			if err := s.skip(); err != nil {
				return nil, err
			}
			continue
		}
		// Both spellings of a declared name are known, as protojson has them.
		fd := md.Fields().ByJSONName(name)
		if fd == nil {
			fd = md.Fields().ByTextName(name)
		}
		if fd == nil {
			return unknownName(name), nil
		}
		w, err := s.field(fd, anys)
		if w != nil || err != nil {
			return w, err
		}
	}
	_, err := s.dec.Token()
	return nil, err
}

// unknownName is the place of a name: the name itself only when it looks like one, as a caller can write anything there.
func unknownName(name string) *where {
	w := &where{}
	if looksLikeAName(name) {
		w.in(name)
	}
	return w
}

func looksLikeAName(s string) bool {
	if s == "" || len(s) > maxName || s[0] >= '0' && s[0] <= '9' {
		return false
	}
	for _, c := range []byte(s) {
		if c != '_' && (c < '0' || c > '9') && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') {
			return false
		}
	}
	return true
}

func (s jsonSearch) field(fd protoreflect.FieldDescriptor, anys int) (*where, error) {
	name := string(fd.Name())
	switch {
	case fd.IsMap():
		ok, err := s.open('{')
		if !ok {
			return nil, err
		}
		for s.dec.More() {
			if _, err := s.dec.Token(); err != nil { // the key, which is data
				return nil, err
			}
			w, err := s.value(fd.MapValue(), anys)
			if w != nil {
				return w.in("*").in(name), nil
			}
			if err != nil {
				return nil, err
			}
		}
	case fd.IsList():
		ok, err := s.open('[')
		if !ok {
			return nil, err
		}
		for i := 0; s.dec.More(); i++ {
			w, err := s.value(fd, anys)
			if w != nil {
				return w.in(strconv.Itoa(i)).in(name), nil
			}
			if err != nil {
				return nil, err
			}
		}
	default:
		w, err := s.value(fd, anys)
		if w != nil {
			w.in(name)
		}
		return w, err
	}
	_, err := s.dec.Token()
	return nil, err
}

// value reads one value of fd.
func (s jsonSearch) value(fd protoreflect.FieldDescriptor, anys int) (*where, error) {
	switch fd.Kind() {
	case protoreflect.MessageKind, protoreflect.GroupKind:
		return s.message(fd.Message(), anys)
	case protoreflect.EnumKind:
		t, err := s.dec.Token()
		if err != nil {
			return nil, err
		}
		// A word that is not declared: the place is the field, and the word, a value, is not said.
		if word, ok := t.(string); ok && fd.Enum().Values().ByName(protoreflect.Name(word)) == nil {
			return &where{}, nil
		}
		return nil, nil
	}
	return nil, s.skip()
}

// any reads an Any: an object whose "@type" says what its other members are.
func (s jsonSearch) any(anys int) (*where, error) {
	var raw json.RawMessage
	if err := s.dec.Decode(&raw); err != nil {
		return nil, err
	}
	if anys >= maxAny {
		return &where{}, nil
	}
	var head struct {
		Type string `json:"@type"`
	}
	if err := json.Unmarshal(raw, &head); err != nil || head.Type == "" {
		return nil, err
	}
	typ, err := protoregistry.GlobalTypes.FindMessageByURL(head.Type)
	if err != nil {
		return nil, err
	}
	md := typ.Descriptor()
	inner := jsonSearch{dec: json.NewDecoder(bytes.NewReader(raw))}
	inner.dec.UseNumber()
	if ok, err := inner.open('{'); !ok {
		return nil, err
	}
	if md.FullName() != anyName && !ownJSON[md.FullName()] {
		return inner.members(md, anys+1, true)
	}
	// A well-known type inside an Any is written as {"@type": ..., "value": ...}.
	for inner.dec.More() {
		t, err := inner.dec.Token()
		if err != nil {
			return nil, err
		}
		switch name, _ := t.(string); name {
		case "@type":
			if err := inner.skip(); err != nil {
				return nil, err
			}
		case "value":
			if w, err := inner.message(md, anys+1); w != nil || err != nil {
				return w, err
			}
		default:
			return unknownName(name), nil
		}
	}
	return nil, nil
}
