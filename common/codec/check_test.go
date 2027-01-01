package codec_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"

	"atoom.id/common/codec"
	commonv1alpha1 "atoom.id/common/gen/atoom/common/v1alpha1"
)

// A registered contract, as a generated package registers one: Flat takes a message with no message in it, and Deep one with a list
// of messages.
var checkService = func() protoreflect.ServiceDescriptor {
	text := func(name string, number int32) *descriptorpb.FieldDescriptorProto {
		return &descriptorpb.FieldDescriptorProto{Name: &name, Number: &number,
			Type: descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum(), Label: descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum()}
	}
	method := func(name, input string) *descriptorpb.MethodDescriptorProto {
		return &descriptorpb.MethodDescriptorProto{Name: &name, InputType: &input, OutputType: proto.String(".atoom.check.v1.Row")}
	}
	file, err := protodesc.NewFile(&descriptorpb.FileDescriptorProto{
		Name: proto.String("atoom/check/v1/check.proto"), Package: proto.String("atoom.check.v1"), Syntax: proto.String("proto3"),
		MessageType: []*descriptorpb.DescriptorProto{
			{Name: proto.String("Row"), Field: []*descriptorpb.FieldDescriptorProto{text("id", 1)}},
			{Name: proto.String("Rows"), Field: []*descriptorpb.FieldDescriptorProto{{
				Name: proto.String("all_rows"), Number: proto.Int32(1), TypeName: proto.String(".atoom.check.v1.Row"),
				Type: descriptorpb.FieldDescriptorProto_TYPE_MESSAGE.Enum(), Label: descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum(),
			}}},
		},
		Service: []*descriptorpb.ServiceDescriptorProto{{
			Name:   proto.String("CheckService"),
			Method: []*descriptorpb.MethodDescriptorProto{method("Flat", ".atoom.check.v1.Row"), method("Deep", ".atoom.check.v1.Rows")},
		}},
	}, protoregistry.GlobalFiles)
	if err != nil {
		panic(err)
	}
	if err := protoregistry.GlobalFiles.RegisterFile(file); err != nil {
		panic(err)
	}
	return file.Services().ByName("CheckService")
}()

// checkServer serves the methods of checkService that are named, each with its options.
func checkServer(t *testing.T, methods map[string][]connect.HandlerOption) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	for name, options := range methods {
		input := checkService.Methods().ByName(protoreflect.Name(name)).Input()
		path := "/atoom.check.v1.CheckService/" + name
		initialize := connect.WithRequestInitializer(func(_ connect.Spec, m any) error {
			*m.(*dynamicpb.Message) = *dynamicpb.NewMessage(input)
			return nil
		})
		mux.Handle(path, connect.NewUnaryHandler(path, func(context.Context, *connect.Request[dynamicpb.Message]) (*connect.Response[commonv1alpha1.Refusal], error) {
			return connect.NewResponse(&commonv1alpha1.Refusal{}), nil
		}, append([]connect.HandlerOption{initialize}, options...)...))
	}
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

func TestCheckUnknownNameLooksInANestedMessage(t *testing.T) {
	const flat = "/atoom.check.v1.CheckService/Flat"
	strict, lenient := codec.HandlerOptions(), codec.CoreHandlerOptions()
	for name, c := range map[string]struct {
		methods map[string][]connect.HandlerOption
		passes  bool
	}{
		"the rule on both methods":    {map[string][]connect.HandlerOption{"Flat": strict, "Deep": strict}, true},
		"the nested method not there": {map[string][]connect.HandlerOption{"Flat": strict}, true},
		"the nested method lenient":   {map[string][]connect.HandlerOption{"Flat": strict, "Deep": lenient}, false},
		"binary left lenient": {map[string][]connect.HandlerOption{"Flat": append(codec.HandlerOptions(), connect.WithCodec(ignoringProto{})),
			"Deep": strict}, false},
	} {
		s := checkServer(t, c.methods)
		if err := codec.CheckUnknownName(context.Background(), s.Client(), s.URL, flat); (err == nil) != c.passes {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// ignoringProto is a binary codec of a host that drops what it does not know.
type ignoringProto struct{}

func (ignoringProto) Name() string                  { return "proto" }
func (ignoringProto) Marshal(m any) ([]byte, error) { return proto.Marshal(m.(proto.Message)) }
func (ignoringProto) Unmarshal(data []byte, m any) error {
	return proto.UnmarshalOptions{DiscardUnknown: true}.Unmarshal(data, m.(proto.Message))
}
