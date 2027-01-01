// Package unknown finds, in a request a handler has read, a field or an enum value that its contract does not declare, and refuses
// the request. atoom.id/common/codec puts it into the options of every handler.
//
// connect-go reads a request with a codec and then runs the interceptors. The codec knows how the request was written, and the
// interceptor can refuse with a Refusal: the codec cannot, as connect-go wraps its error. So what the codec has to say travels in
// the message itself, as one field of a reserved number that only this process can write, and the interceptor takes it out again:
//
//   - a codec of JSON, which drops what it does not know, writes the place of an unknown name ([Found]);
//   - the codecs of a handler that reads leniently write that nothing is to be looked for ([Ignore]).
//
// A message without either is looked through: its unknown fields, and its enum numbers, at every depth.
package unknown

import (
	"bytes"
	"crypto/rand"
	"strconv"
	"strings"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
)

// Reason is the reason word of the Refusal.
const Reason = "unknown_name"

// The bounds of what is said and done for one request.
const (
	maxName = 64  // the longest unknown name that the answer repeats
	maxPath = 256 // the longest place that the answer says
	maxAny  = 16  // how many messages of type Any may lie inside one another: each level is read again
)

// marker is the field number that carries the word of a codec: one of the numbers Protobuf reserves for its implementation, which
// no contract can declare.
const marker protowire.Number = 19999

// nonce makes the marker one that a caller cannot write.
var nonce = func() []byte {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // it does not fail
	return b
}()

const (
	markFound  = 'f' // followed by the place
	markIgnore = 'i'
)

func mark(kind byte, place string) []byte {
	payload := append(append(bytes.Clone(nonce), kind), place...)
	return protowire.AppendBytes(protowire.AppendTag(nil, marker, protowire.BytesType), payload)
}

var ignoreMark = mark(markIgnore, "")

// Ignore marks m as read leniently: [Check] looks for nothing in it.
func Ignore(m proto.Message) {
	r := m.ProtoReflect()
	r.SetUnknown(append(bytes.Clone(r.GetUnknown()), ignoreMark...))
}

// found reads the mark of a codec that has found an unknown name: the only unknown field there is, with this process's nonce.
func found(u []byte) (place string, ok bool) {
	num, typ, n := protowire.ConsumeTag(u)
	if n < 0 || num != marker || typ != protowire.BytesType {
		return "", false
	}
	payload, m := protowire.ConsumeBytes(u[n:])
	if m < 0 || n+m != len(u) {
		return "", false
	}
	rest, ok := bytes.CutPrefix(payload, nonce)
	if !ok || len(rest) == 0 || rest[0] != markFound {
		return "", false
	}
	return string(rest[1:]), true
}

// Check returns nil when m, a request that a handler has read, holds only what its contract declares, and the refusal otherwise. It
// removes the mark of the codec, so that the handler gets the message as it was read. A refused message reaches no handler, so what
// a handler would clear after use is cleared here: the octets of every bytes field are zeroed.
func Check(m proto.Message) error {
	if refused := check(m); refused != nil {
		return refused
	}
	return nil
}

// check is Check with the refusal as the error of connect-go.
func check(m proto.Message) *connect.Error {
	r := m.ProtoReflect()
	if u := r.GetUnknown(); len(u) > 0 {
		if rest, ok := bytes.CutSuffix(u, ignoreMark); ok {
			clear(u[len(rest):])
			r.SetUnknown(rest)
			return nil
		}
		if place, ok := found(u); ok {
			clear(u)
			r.SetUnknown(nil)
			wipe(r)
			return refuse(place)
		}
	}
	if w := walk(r, 0); w != nil {
		place := w.String()
		wipe(r)
		return refuse(place)
	}
	return nil
}

// wipe zeroes the octets of the bytes fields of m, at any depth, and of the fields it does not know.
func wipe(m protoreflect.Message) {
	clear(m.GetUnknown())
	one := func(fd protoreflect.FieldDescriptor, v protoreflect.Value) {
		switch fd.Kind() {
		case protoreflect.BytesKind:
			clear(v.Bytes())
		case protoreflect.MessageKind, protoreflect.GroupKind:
			wipe(v.Message())
		}
	}
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case fd.IsMap():
			v.Map().Range(func(_ protoreflect.MapKey, value protoreflect.Value) bool {
				one(fd.MapValue(), value)
				return true
			})
		case fd.IsList():
			for i := range v.List().Len() {
				one(fd, v.List().Get(i))
			}
		default:
			one(fd, v)
		}
		return true
	})
}

// where is a place in a request, as its segments from the inside out.
type where struct{ segments []string }

// in adds the segment that holds w.
func (w *where) in(segment string) *where {
	w.segments = append(w.segments, segment)
	return w
}

// String is the place as the Refusal says it: the segments from the outside in, joined by dots, as many of them as fit in maxPath.
func (w *where) String() string {
	var b strings.Builder
	for i := len(w.segments) - 1; i >= 0; i-- {
		s := w.segments[i]
		if b.Len()+len(s)+1 > maxPath {
			break
		}
		if b.Len() > 0 {
			b.WriteByte('.')
		}
		b.WriteString(s)
	}
	return b.String()
}

const anyName protoreflect.FullName = "google.protobuf.Any"

// walk looks through a decoded message: the binary codec keeps what it does not know, and an enum of proto3 holds any number.
func walk(m protoreflect.Message, anys int) *where {
	if u := m.GetUnknown(); len(u) > 0 {
		w := &where{}
		if num, _, n := protowire.ConsumeTag(u); n > 0 {
			return w.in(strconv.Itoa(int(num)))
		}
		return w
	}
	if m.Descriptor().FullName() == anyName {
		return walkAny(m, anys)
	}
	// The fields are walked in the order of the contract, so that the same request is refused with the same place; only the entries
	// of a map have no order.
	fields := m.Descriptor().Fields()
	for i := range fields.Len() {
		fd := fields.Get(i)
		value := fd
		if fd.IsMap() {
			value = fd.MapValue()
		}
		// Only an enum and a message can hold something undeclared.
		if k := value.Kind(); k != protoreflect.EnumKind && k != protoreflect.MessageKind && k != protoreflect.GroupKind || !m.Has(fd) {
			continue
		}
		if w := walkField(fd, m.Get(fd), anys); w != nil {
			return w.in(string(fd.Name()))
		}
	}
	return nil
}

// walkField looks through what a field holds, and returns the place inside the field.
func walkField(fd protoreflect.FieldDescriptor, v protoreflect.Value, anys int) *where {
	switch {
	case fd.IsMap():
		var out *where
		v.Map().Range(func(_ protoreflect.MapKey, value protoreflect.Value) bool {
			if w := walkValue(fd.MapValue(), value, anys); w != nil {
				// A key of a map is data, and so it is not said.
				out = w.in("*")
			}
			return out == nil
		})
		return out
	case fd.IsList():
		list := v.List()
		for i := range list.Len() {
			if w := walkValue(fd, list.Get(i), anys); w != nil {
				return w.in(strconv.Itoa(i))
			}
		}
		return nil
	default:
		return walkValue(fd, v, anys)
	}
}

func walkValue(fd protoreflect.FieldDescriptor, v protoreflect.Value, anys int) *where {
	switch fd.Kind() {
	case protoreflect.EnumKind:
		if fd.Enum().Values().ByNumber(v.Enum()) == nil {
			return &where{} // the place is the field; the number is a value, and is not said
		}
	case protoreflect.MessageKind, protoreflect.GroupKind:
		return walk(v.Message(), anys)
	}
	return nil
}

// walkAny looks into the message an Any holds, when this program knows its type. Bytes of a type it does not know, and bytes that
// do not read as their type, are left to whoever opens them.
func walkAny(m protoreflect.Message, anys int) *where {
	fields := m.Descriptor().Fields()
	url, value := fields.ByName("type_url"), fields.ByName("value")
	if url == nil || value == nil {
		return nil
	}
	typ, err := protoregistry.GlobalTypes.FindMessageByURL(m.Get(url).String())
	if err != nil {
		return nil
	}
	if anys >= maxAny {
		return &where{}
	}
	inner := typ.New()
	if proto.Unmarshal(m.Get(value).Bytes(), inner.Interface()) != nil {
		return nil
	}
	return walk(inner, anys+1)
}
