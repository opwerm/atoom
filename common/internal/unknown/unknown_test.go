package unknown

import (
	"bytes"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// holder is a message with bytes in every place that a field can have them.
func holder(t *testing.T) protoreflect.MessageDescriptor {
	t.Helper()
	field := func(name string, number int32, kind descriptorpb.FieldDescriptorProto_Type, typeName string, repeated bool) *descriptorpb.FieldDescriptorProto {
		f := &descriptorpb.FieldDescriptorProto{Name: &name, Number: &number, Type: &kind, Label: descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum()}
		if repeated {
			f.Label = descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum()
		}
		if typeName != "" {
			f.TypeName = &typeName
		}
		return f
	}
	const (
		raw     = descriptorpb.FieldDescriptorProto_TYPE_BYTES
		message = descriptorpb.FieldDescriptorProto_TYPE_MESSAGE
	)
	file, err := protodesc.NewFile(&descriptorpb.FileDescriptorProto{
		Name: proto.String("holder.proto"), Package: proto.String("holder"), Syntax: proto.String("proto3"),
		MessageType: []*descriptorpb.DescriptorProto{{
			Name: proto.String("Holder"),
			Field: []*descriptorpb.FieldDescriptorProto{
				field("one", 1, raw, "", false),
				field("list", 2, raw, "", true),
				field("map", 3, message, ".holder.Holder.MapEntry", true),
				field("child", 4, message, ".holder.Holder", false),
			},
			NestedType: []*descriptorpb.DescriptorProto{{
				Name:    proto.String("MapEntry"),
				Field:   []*descriptorpb.FieldDescriptorProto{field("key", 1, descriptorpb.FieldDescriptorProto_TYPE_STRING, "", false), field("value", 2, raw, "", false)},
				Options: &descriptorpb.MessageOptions{MapEntry: proto.Bool(true)},
			}},
		}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return file.Messages().ByName("Holder")
}

func TestARefusedMessageHoldsNoOctets(t *testing.T) {
	md := holder(t)
	fields := md.Fields()
	made := func() (*dynamicpb.Message, [][]byte) {
		held := make([][]byte, 4)
		for i := range held {
			held[i] = []byte("123456")
		}
		m := dynamicpb.NewMessage(md)
		m.Set(fields.ByName("one"), protoreflect.ValueOfBytes(held[0]))
		m.Mutable(fields.ByName("list")).List().Append(protoreflect.ValueOfBytes(held[1]))
		m.Mutable(fields.ByName("map")).Map().Set(protoreflect.ValueOfString("k").MapKey(), protoreflect.ValueOfBytes(held[2]))
		m.Mutable(fields.ByName("child")).Message().Set(fields.ByName("one"), protoreflect.ValueOfBytes(held[3]))
		return m, held
	}
	for name, add := range map[string]func(*dynamicpb.Message){
		"a name that a codec found": func(m *dynamicpb.Message) { m.SetUnknown(mark(markFound, "x")) },
		"a field found by the walk": func(m *dynamicpb.Message) {
			m.SetUnknown(protowire.AppendString(protowire.AppendTag(nil, 9, protowire.BytesType), "123456"))
		},
	} {
		m, held := made()
		add(m)
		unread := m.GetUnknown()
		if Check(m) == nil {
			t.Fatalf("%s: not refused", name)
		}
		for i, b := range append(held, unread) {
			if !bytes.Equal(b, make([]byte, len(b))) {
				t.Errorf("%s: the octets %d are left: %q", name, i, b)
			}
		}
	}
	// A message that is served keeps what it holds.
	m, held := made()
	if err := Check(m); err != nil || string(held[0]) != "123456" {
		t.Errorf("%v %q", err, held[0])
	}
}

func TestTheNoteLeavesNothingBehind(t *testing.T) {
	m := wrapperspb.String("v")
	Ignore(m)
	note := m.ProtoReflect().GetUnknown()
	if err := Check(m); err != nil || len(m.ProtoReflect().GetUnknown()) != 0 {
		t.Fatalf("%v", err)
	}
	if !bytes.Equal(note, make([]byte, len(note))) {
		t.Errorf("the octets of the note are left: %x", []byte(note))
	}
}

func TestANameThatBeginsWithADigitIsNotRepeated(t *testing.T) {
	for name, said := range map[string]bool{"a1": true, "_1": true, "1a": false, "42": false} {
		if looksLikeAName(name) != said {
			t.Errorf("%q: %v", name, !said)
		}
	}
}
