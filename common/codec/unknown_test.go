package codec_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/structpb"

	"atoom.id/common/call"
	"atoom.id/common/codec"
	commonv1alpha1 "atoom.id/common/gen/atoom/common/v1alpha1"
	"atoom.id/common/observe"
	"atoom.id/common/refusal"
)

// The contract of these tests, in two releases: the newer one has one more field in each message, one more member of the oneof and
// one more value of the enum. A server has the older one, and a caller the newer one.
var olderRequest, newerRequest = requestOf(false), requestOf(true)

func requestOf(newer bool) protoreflect.MessageDescriptor {
	field := func(name string, number int32, kind descriptorpb.FieldDescriptorProto_Type, typeName string) *descriptorpb.FieldDescriptorProto {
		f := &descriptorpb.FieldDescriptorProto{Name: &name, Number: &number, Type: &kind, Label: descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum()}
		if typeName != "" {
			f.TypeName = &typeName
		}
		return f
	}
	repeated := func(f *descriptorpb.FieldDescriptorProto) *descriptorpb.FieldDescriptorProto {
		f.Label = descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum()
		return f
	}
	inOneof := func(f *descriptorpb.FieldDescriptorProto) *descriptorpb.FieldDescriptorProto {
		f.OneofIndex = proto.Int32(0)
		return f
	}
	const (
		text     = descriptorpb.FieldDescriptorProto_TYPE_STRING
		integer  = descriptorpb.FieldDescriptorProto_TYPE_INT64
		enum     = descriptorpb.FieldDescriptorProto_TYPE_ENUM
		message  = descriptorpb.FieldDescriptorProto_TYPE_MESSAGE
		nested   = ".atoom.test.v1.Nested"
		op       = ".atoom.test.v1.Op"
		labels   = ".atoom.test.v1.Request.LabelsEntry"
		modes    = ".atoom.test.v1.Request.ModesEntry"
		anyType  = ".google.protobuf.Any"
		jsonType = ".google.protobuf.Struct"
	)
	entry := func(name string, value *descriptorpb.FieldDescriptorProto) *descriptorpb.DescriptorProto {
		return &descriptorpb.DescriptorProto{Name: &name, Field: []*descriptorpb.FieldDescriptorProto{field("key", 1, text, ""), value},
			Options: &descriptorpb.MessageOptions{MapEntry: proto.Bool(true)}}
	}
	values := []*descriptorpb.EnumValueDescriptorProto{
		{Name: proto.String("OP_UNSPECIFIED"), Number: proto.Int32(0)},
		{Name: proto.String("OP_EQ"), Number: proto.Int32(1)},
	}
	inner := []*descriptorpb.FieldDescriptorProto{field("name", 1, text, ""), field("nested", 2, message, nested)}
	outer := []*descriptorpb.FieldDescriptorProto{
		field("name", 1, text, ""),
		field("nested", 2, message, nested),
		repeated(field("items", 3, message, nested)),
		repeated(field("labels", 4, message, labels)),
		inOneof(field("picked", 5, message, nested)),
		inOneof(field("text", 6, text, "")),
		field("op", 7, enum, op),
		repeated(field("ops", 8, enum, op)),
		repeated(field("modes", 9, message, modes)),
		field("extra", 10, message, anyType),
		field("data", 11, message, jsonType),
		field("time_ms", 12, integer, ""),
	}
	if newer {
		values = append(values, &descriptorpb.EnumValueDescriptorProto{Name: proto.String("OP_NEW"), Number: proto.Int32(2)})
		inner = append(inner, field("added", 100, text, ""))
		// The members of a oneof are declared together.
		outer = append(slices.Insert(outer, 6, inOneof(field("number", 13, integer, ""))), field("added", 100, text, ""))
	}
	file, err := protodesc.NewFile(&descriptorpb.FileDescriptorProto{
		Name: proto.String("atoom/test/v1/test.proto"), Package: proto.String("atoom.test.v1"), Syntax: proto.String("proto3"),
		Dependency: []string{"google/protobuf/any.proto", "google/protobuf/struct.proto"},
		EnumType:   []*descriptorpb.EnumDescriptorProto{{Name: proto.String("Op"), Value: values}},
		MessageType: []*descriptorpb.DescriptorProto{
			{Name: proto.String("Nested"), Field: inner},
			{
				Name: proto.String("Request"), Field: outer,
				OneofDecl:  []*descriptorpb.OneofDescriptorProto{{Name: proto.String("choice")}},
				NestedType: []*descriptorpb.DescriptorProto{entry("LabelsEntry", field("value", 2, message, nested)), entry("ModesEntry", field("value", 2, enum, op))},
			},
		},
	}, protoregistry.GlobalFiles)
	if err != nil {
		panic(err)
	}
	_, _ = anypb.File_google_protobuf_any_proto, structpb.File_google_protobuf_struct_proto
	return file.Messages().ByName("Request")
}

// spy is a server of the older contract, and what reached its handler and the host's interceptor.
type spy struct {
	*httptest.Server
	handled, ruled atomic.Int32

	mu   sync.Mutex
	last proto.Message
}

func older() connect.HandlerOption {
	return connect.WithRequestInitializer(func(_ connect.Spec, m any) error {
		*m.(*dynamicpb.Message) = *dynamicpb.NewMessage(olderRequest)
		return nil
	})
}

func newSpy(t *testing.T, options func(...connect.HandlerOption) []connect.HandlerOption, host ...connect.HandlerOption) *spy {
	t.Helper()
	s := &spy{}
	rule := connect.WithInterceptors(connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, r connect.AnyRequest) (connect.AnyResponse, error) {
			s.ruled.Add(1)
			return next(ctx, r)
		}
	}))
	mux := http.NewServeMux()
	mux.Handle(procedure, connect.NewUnaryHandler(procedure, func(_ context.Context, r *connect.Request[dynamicpb.Message]) (*connect.Response[commonv1alpha1.Refusal], error) {
		s.handled.Add(1)
		s.mu.Lock()
		s.last = r.Msg
		s.mu.Unlock()
		return connect.NewResponse(&commonv1alpha1.Refusal{}), nil
	}, options(append([]connect.HandlerOption{older(), rule}, host...)...)...))
	s.Server = httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

// refusalIn reads the refusal of a Connect error answered in JSON to a plain HTTP request.
func refusalIn(t *testing.T, s *httptest.Server, contentType string, body []byte) (code connect.Code, reason, field string, size int) {
	t.Helper()
	client := connect.NewClient[raw, commonv1alpha1.Refusal](s.Client(), s.URL+procedure, connect.WithCodec(rawCodec{contentType}))
	_, err := client.CallUnary(context.Background(), connect.NewRequest(&raw{body}))
	if err == nil {
		return 0, "", "", 0
	}
	reason, _ = refusal.Reason(err)
	field, _ = refusal.FieldPath(err)
	return connect.CodeOf(err), reason, field, len(err.Error()) + len(field)
}

// raw is a request as its bytes, and rawCodec sends them as they are, under the name of a codec.
type raw struct{ body []byte }

type rawCodec struct{ name string }

func (c rawCodec) Name() string                  { return c.name }
func (c rawCodec) Marshal(m any) ([]byte, error) { return m.(*raw).body, nil }
func (c rawCodec) Unmarshal(data []byte, m any) error {
	if c.name == "json" {
		return protojson.Unmarshal(data, m.(proto.Message))
	}
	return proto.Unmarshal(data, m.(proto.Message))
}

// answerOf is the HTTP answer to a request given as its bytes.
func answerOf(t *testing.T, s *httptest.Server, contentType string, body []byte) (int, string) {
	t.Helper()
	status, answer := post(t, s, contentType, body)
	return status, string(answer)
}

// newerMessage is a request of the newer contract, written as JSON.
func newerMessage(t *testing.T, body string) *dynamicpb.Message {
	t.Helper()
	m := dynamicpb.NewMessage(newerRequest)
	if err := protojson.Unmarshal([]byte(body), m); err != nil {
		t.Fatalf("%s: %v", body, err)
	}
	return m
}

func binaryOf(t *testing.T, body string) []byte {
	t.Helper()
	b, err := proto.Marshal(newerMessage(t, body))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// places are the requests with one thing that the older contract does not declare, and the place that the refusal says for the JSON
// and for the binary form of each.
var places = []struct{ name, body, json, binary string }{
	{"a field at the top", `{"name":"a","added":"v"}`, "added", "100"},
	{"a field in a nested message", `{"nested":{"nested":{"added":"v"}}}`, "nested.nested.added", "nested.nested.100"},
	{"a field in a list", `{"items":[{},{"added":"v"}]}`, "items.1.added", "items.1.100"},
	{"a field in a value of a map", `{"labels":{"secret-key":{"added":"v"}}}`, "labels.*.added", "labels.*.100"},
	{"a field in a member of a oneof", `{"picked":{"added":"v"}}`, "picked.added", "picked.100"},
	{"a new member of a oneof", `{"number":"7"}`, "number", "13"},
	{"an unknown enum value", `{"op":"OP_NEW"}`, "op", "op"},
	{"an unknown enum value in a list", `{"ops":["OP_EQ","OP_NEW"]}`, "ops.1", "ops.1"},
	{"an unknown enum value in a map", `{"modes":{"secret-key":"OP_NEW"}}`, "modes.*", "modes.*"},
}

func TestAnUnknownNameIsRefusedWhereverItStands(t *testing.T) {
	s := newSpy(t, codec.HandlerOptions)
	for _, p := range places {
		for contentType, want := range map[string]struct {
			body  []byte
			field string
		}{"json": {[]byte(p.body), p.json}, "proto": {binaryOf(t, p.body), p.binary}} {
			// Twice: a refused request changes nothing, and is refused again.
			for range 2 {
				code, reason, field, _ := refusalIn(t, s.Server, contentType, want.body)
				if code != connect.CodeInvalidArgument || reason != "unknown_name" || field != want.field {
					t.Errorf("%s (%s): %v %q %q, want the field %q", p.name, contentType, code, reason, field, want.field)
				}
			}
		}
	}
	if s.handled.Load() != 0 || s.ruled.Load() != 0 {
		t.Errorf("the handler ran %d times and the host's rule %d times", s.handled.Load(), s.ruled.Load())
	}
}

func TestAnUnknownEnumNumberIsRefused(t *testing.T) {
	s := newSpy(t, codec.HandlerOptions)
	for body, want := range map[string]string{
		`{"op":7}`:              "op",
		`{"ops":[1,7]}`:         "ops.1",
		`{"modes":{"k":-1}}`:    "modes.*",
		`{"nested":{},"op":99}`: "op",
	} {
		if _, reason, field, _ := refusalIn(t, s.Server, "json", []byte(body)); reason != "unknown_name" || field != want {
			t.Errorf("%s: %q %q, want %q", body, reason, field, want)
		}
	}
	number := protowire.AppendVarint(protowire.AppendTag(nil, 7, protowire.VarintType), 7)
	if _, reason, field, _ := refusalIn(t, s.Server, "proto", number); reason != "unknown_name" || field != "op" {
		t.Errorf("in binary: %q %q", reason, field)
	}
}

func TestAnUnknownNameInsideAnAnyIsRefused(t *testing.T) {
	s := newSpy(t, codec.HandlerOptions)
	const url = "type.googleapis.com/atoom.common.v1alpha1.Refusal"
	whole, err := proto.Marshal(&commonv1alpha1.Refusal{Reason: "r"})
	if err != nil {
		t.Fatal(err)
	}
	whole = protowire.AppendString(protowire.AppendTag(whole, 100, protowire.BytesType), "v")
	message := dynamicpb.NewMessage(olderRequest)
	message.Set(olderRequest.Fields().ByName("extra"), protoreflect.ValueOfMessage((&anypb.Any{TypeUrl: url, Value: whole}).ProtoReflect()))
	binary, err := proto.Marshal(message)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		contentType, field string
		body               []byte
	}{
		{"json", "extra.added", []byte(`{"extra":{"added":"v","@type":"` + url + `"}}`)},
		{"json", "extra.added", []byte(`{"extra":{"@type":"type.googleapis.com/google.protobuf.Struct","value":{},"added":1}}`)},
		{"proto", "extra.100", binary},
	} {
		if _, reason, field, _ := refusalIn(t, s.Server, c.contentType, c.body); reason != "unknown_name" || field != c.field {
			t.Errorf("%s %q: %q %q, want %q", c.contentType, c.body, reason, field, c.field)
		}
	}
	// Any that lie in one another without an end are refused, and not followed.
	deep := `{"@type":"type.googleapis.com/google.protobuf.Any","value":`
	body := `{"extra":` + strings.Repeat(deep, 40) + `{"@type":"` + url + `"}` + strings.Repeat("}", 40) + `}`
	if _, reason, _, _ := refusalIn(t, s.Server, "json", []byte(body)); reason != "unknown_name" {
		t.Errorf("many Any: %q", reason)
	}
}

// Both spellings of a declared name are known, and the keys of a map and of a Struct are data.
func TestWhatIsDeclaredIsServed(t *testing.T) {
	s := newSpy(t, codec.HandlerOptions)
	bodies := []string{
		`{"time_ms":"1"}`, `{"timeMs":"1"}`, `{"nested":null,"op":null,"items":[]}`, `{"op":1,"ops":["OP_EQ",0]}`,
		`{"labels":{"added":{}},"modes":{"added":"OP_EQ"}}`, `{"data":{"added":{"added":[null]}}}`,
		`{"extra":{"@type":"type.googleapis.com/atoom.common.v1alpha1.Refusal","reason":"r","fieldPath":"x"}}`,
	}
	for i, body := range bodies {
		for contentType, b := range map[string][]byte{"json": []byte(body), "proto": nil} {
			if contentType == "proto" {
				m := dynamicpb.NewMessage(olderRequest)
				if err := protojson.Unmarshal([]byte(body), m); err != nil {
					t.Fatal(err)
				}
				var err error
				if b, err = proto.Marshal(m); err != nil {
					t.Fatal(err)
				}
			}
			if code, reason, field, _ := refusalIn(t, s.Server, contentType, b); code != 0 {
				t.Errorf("%d %s (%s): %v %q %q", i, body, contentType, code, reason, field)
			}
		}
	}
}

// The refusal of a request made to harm says little, whatever the request holds.
func TestAHostileRequestIsRefusedWithAShortAnswer(t *testing.T) {
	s := newSpy(t, codec.HandlerOptions)
	long := strings.Repeat("a", 1<<20)
	var many, manyBinary bytes.Buffer
	many.WriteByte('{')
	for i := range 100_000 {
		if i > 0 {
			many.WriteByte(',')
		}
		many.WriteString(`"u` + strconv.Itoa(i) + `":1`)
		manyBinary.Write(protowire.AppendVarint(protowire.AppendTag(nil, protowire.Number(1000+i), protowire.VarintType), 1))
	}
	many.WriteByte('}')
	deepKnown := strings.Repeat(`{"nested":`, 5000) + `{"added":1}` + strings.Repeat("}", 5000)
	deepUnknown := `{"added":` + strings.Repeat("[", 9000) + strings.Repeat("]", 9000) + `}`
	for name, c := range map[string]struct {
		contentType string
		body        []byte
		field       func(string) bool
	}{
		"a very long name":                 {"json", []byte(`{"` + long + `":1}`), func(f string) bool { return f == "" }},
		"a very long name under a field":   {"json", []byte(`{"nested":{"` + long + `":1}}`), func(f string) bool { return f == "nested" }},
		"a name of 64":                     {"json", []byte(`{"` + long[:64] + `":1}`), func(f string) bool { return f == long[:64] }},
		"a name of 65":                     {"json", []byte(`{"` + long[:65] + `":1}`), func(f string) bool { return f == "" }},
		"a name with control characters":   {"json", []byte(`{"a\u0001\nb":1}`), func(f string) bool { return f == "" }},
		"a name with a space":              {"json", []byte(`{"a secret value":1}`), func(f string) bool { return f == "" }},
		"100,000 unknown names":            {"json", many.Bytes(), func(f string) bool { return f == "u0" }},
		"100,000 unknown numbers":          {"proto", manyBinary.Bytes(), func(f string) bool { return f == "1000" }},
		"deep nesting of declared fields":  {"json", []byte(deepKnown), func(f string) bool { return len(f) <= 256 && strings.HasPrefix(f, "nested.nested") }},
		"deep nesting of an unknown value": {"json", []byte(deepUnknown), func(f string) bool { return f == "added" }},
	} {
		code, reason, field, size := refusalIn(t, s.Server, c.contentType, c.body)
		if code != connect.CodeInvalidArgument || reason != "unknown_name" || !c.field(field) || size > 1024 {
			t.Errorf("%s: %v %q, a field of %d bytes (%.80q), %d bytes of text", name, code, reason, len(field), field, size)
		}
	}
	// Deeper than protojson reads is invalid, as it was.
	tooDeep := `{"added":` + strings.Repeat("[", 100_000) + strings.Repeat("]", 100_000) + `}`
	if status, answer := answerOf(t, s.Server, "application/json", []byte(tooDeep)); status != http.StatusBadRequest || len(answer) > 1024 {
		t.Errorf("too deep: %d %.200s", status, answer)
	}
	if s.handled.Load() != 0 {
		t.Errorf("the handler ran %d times", s.handled.Load())
	}
}

// A request that cannot be read stays an error with no value of it, also when it has an unknown name.
func TestAMalformedRequestWithAnUnknownNameIsInvalidJSON(t *testing.T) {
	s := newSpy(t, codec.HandlerOptions)
	status, answer := answerOf(t, s.Server, "application/json", []byte(`{"added":1,"timeMs":"made-up"}`))
	if status != http.StatusBadRequest || !strings.Contains(answer, "invalid JSON") || strings.Contains(answer, "made-up") {
		t.Errorf("%d %s", status, answer)
	}
}

func TestTheSwitchOff(t *testing.T) {
	s := newSpy(t, codec.HandlerOptions, codec.IgnoreUnknown())
	for _, p := range places {
		for contentType, body := range map[string][]byte{"json": []byte(p.body), "proto": binaryOf(t, p.body)} {
			if code, reason, field, _ := refusalIn(t, s.Server, contentType, body); code != 0 {
				t.Errorf("%s (%s): %v %q %q", p.name, contentType, code, reason, field)
			}
		}
	}
}

// With the refusal off, the handler gets the message as it was before record 0104: in binary with its unknown fields and no other.
func TestALeftAsideMessageIsAsItWasRead(t *testing.T) {
	s := newSpy(t, codec.CoreHandlerOptions)
	body := binaryOf(t, `{"name":"a","added":"v"}`)
	for contentType, want := range map[string]int{"json": 0, "proto": 1} {
		b := body
		if contentType == "json" {
			b = []byte(`{"name":"a","added":"v"}`)
		}
		if code, reason, _, _ := refusalIn(t, s.Server, contentType, b); code != 0 {
			t.Fatalf("%s: %v %q", contentType, code, reason)
		}
		unknown := s.last.ProtoReflect().GetUnknown()
		// The order of the fields in a marshalled dynamic message is not fixed, so the unknown one may stand anywhere.
		if (want == 0) != (len(unknown) == 0) || want == 1 && !bytes.Contains(body, unknown) {
			t.Errorf("%s: the handler got the unknown fields %x of %x", contentType, unknown, body)
		}
	}
}

// The key and seal contracts read as before, and refuse when the host switches it on.
func TestTheCoreContractsRefuseOnlyWhenSwitchedOn(t *testing.T) {
	core := newSpy(t, codec.CoreHandlerOptions)
	on := newSpy(t, codec.CoreHandlerOptions, codec.RefuseUnknown())
	// A switch that a host wraps in an option of its own counts too.
	wrapped := newSpy(t, codec.CoreHandlerOptions, connect.WithHandlerOptions(codec.RefuseUnknown()))
	for _, p := range places {
		for contentType, body := range map[string][]byte{"json": []byte(p.body), "proto": binaryOf(t, p.body)} {
			if code, reason, field, _ := refusalIn(t, core.Server, contentType, body); code != 0 {
				t.Errorf("as it was: %s (%s): %v %q %q", p.name, contentType, code, reason, field)
			}
			for _, s := range []*spy{on, wrapped} {
				if _, reason, _, _ := refusalIn(t, s.Server, contentType, body); reason != "unknown_name" {
					t.Errorf("switched on: %s (%s): %q", p.name, contentType, reason)
				}
			}
		}
	}
}

// The pair that an update must get right: a server whose contract lacks what a newer caller sends, over each protocol and codec.
func TestAnOlderServerRefusesANewerCaller(t *testing.T) {
	s := newSpy(t, codec.HandlerOptions)
	for name, options := range map[string][]connect.ClientOption{
		"Connect, binary": nil,
		"Connect, JSON":   {codec.JSONClient()},
		"gRPC-Web, JSON":  {connect.WithGRPCWeb(), codec.JSONClient()},
	} {
		client := connect.NewClient[dynamicpb.Message, commonv1alpha1.Refusal](s.Client(), s.URL+procedure, append(call.ClientOptions(), options...)...)
		_, err := client.CallUnary(context.Background(), connect.NewRequest(newerMessage(t, `{"name":"a","added":"v"}`)))
		if reason, _ := refusal.Reason(err); connect.CodeOf(err) != connect.CodeInvalidArgument || reason != "unknown_name" {
			t.Errorf("%s: %v", name, err)
		}
		// Without the new field the newer caller is served.
		if _, err := client.CallUnary(context.Background(), connect.NewRequest(newerMessage(t, `{"name":"a"}`))); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if s.handled.Load() != 3 {
		t.Errorf("the handler ran %d times", s.handled.Load())
	}
}

// A client goes on ignoring what it does not know in an answer.
func TestAClientIgnoresAnUnknownNameInAnAnswer(t *testing.T) {
	for _, answer := range []struct{ contentType, body string }{
		{"application/json", `{"reason":"r","added":1}`},
		{"application/proto", string(protowire.AppendString(protowire.AppendTag(nil, 100, protowire.BytesType), "v"))},
	} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", answer.contentType)
			_, _ = io.WriteString(w, answer.body)
		}))
		t.Cleanup(s.Close)
		options := call.ClientOptions()
		if answer.contentType == "application/json" {
			options = append(options, codec.JSONClient())
		}
		client := connect.NewClient[commonv1alpha1.Refusal, commonv1alpha1.Refusal](s.Client(), s.URL+procedure, options...)
		if _, err := client.CallUnary(context.Background(), connect.NewRequest(&commonv1alpha1.Refusal{})); err != nil {
			t.Errorf("%s: %v", answer.contentType, err)
		}
	}
}

// A request stream: the message that is refused ends the call, whatever the handler does with the error.
func TestARefusedStream(t *testing.T) {
	for name, options := range map[string][]connect.ClientOption{
		"Connect, binary": nil, "Connect, JSON": {codec.JSONClient()}, "gRPC": {connect.WithGRPC()},
	} {
		for _, swallow := range []bool{false, true} {
			var got atomic.Int32
			mux := http.NewServeMux()
			mux.Handle(procedure, connect.NewClientStreamHandler(procedure,
				func(_ context.Context, stream *connect.ClientStream[dynamicpb.Message]) (*connect.Response[commonv1alpha1.Refusal], error) {
					for stream.Receive() {
						got.Add(1)
					}
					if err := stream.Err(); err != nil && !swallow {
						return nil, connect.NewError(connect.CodeInternal, err)
					}
					return connect.NewResponse(&commonv1alpha1.Refusal{}), nil
				}, codec.HandlerOptions(older())...))
			s := httptest.NewUnstartedServer(mux)
			s.EnableHTTP2 = true
			s.StartTLS()
			t.Cleanup(s.Close)
			client := connect.NewClient[dynamicpb.Message, commonv1alpha1.Refusal](s.Client(), s.URL+procedure, options...)
			stream := client.CallClientStream(context.Background())
			for _, body := range []string{`{"name":"a"}`, `{"name":"b","added":"v"}`, `{"name":"c"}`} {
				if err := stream.Send(newerMessage(t, body)); err != nil {
					break // the server has answered
				}
			}
			_, err := stream.CloseAndReceive()
			reason, _ := refusal.Reason(err)
			field, _ := refusal.FieldPath(err)
			if connect.CodeOf(err) != connect.CodeInvalidArgument || reason != "unknown_name" {
				t.Errorf("%s, swallow %v: %v", name, swallow, err)
			}
			if want := map[bool]string{true: "added", false: "100"}[strings.HasSuffix(name, "JSON")]; field != want {
				t.Errorf("%s: field %q", name, field)
			}
			if got.Load() != 1 {
				t.Errorf("%s: the handler got %d messages", name, got.Load())
			}
		}
	}
}

type outcomes struct {
	mu   sync.Mutex
	seen []string
}

func (o *outcomes) Start(ctx context.Context, op observe.Op) (context.Context, func(observe.Outcome)) {
	return ctx, func(out observe.Outcome) {
		o.mu.Lock()
		defer o.mu.Unlock()
		o.seen = append(o.seen, op.Side.String()+" "+out.Code+" "+out.Reason+" "+out.UnknownField)
	}
}

// The observer of the server is told the place, and that of a caller, which got it from a peer, is not.
func TestTheObserverIsToldOfAnUnknownName(t *testing.T) {
	o := &outcomes{}
	defer observe.Set(o, nil)()
	s := newSpy(t, codec.HandlerOptions)
	client := connect.NewClient[dynamicpb.Message, commonv1alpha1.Refusal](s.Client(), s.URL+procedure, call.ClientOptions()...)
	_, err := client.CallUnary(context.Background(), connect.NewRequest(newerMessage(t, `{"nested":{"added":"v"}}`)))
	if err == nil {
		t.Fatal("served")
	}
	s.Close()
	want := map[string]bool{"server invalid_argument unknown_name nested.100": true, "client invalid_argument unknown_name ": true}
	if len(o.seen) != 2 || !want[o.seen[0]] || !want[o.seen[1]] {
		t.Errorf("%q", o.seen)
	}
}

func TestCheckUnknownName(t *testing.T) {
	ours := server[commonv1alpha1.Refusal](t, codec.HandlerOptions()...)
	if err := codec.CheckUnknownName(context.Background(), ours.Client(), ours.URL, procedure); err != nil {
		t.Error(err)
	}
	for name, s := range map[string]*httptest.Server{
		"without the codec": server[commonv1alpha1.Refusal](t),
		"with it off":       server[commonv1alpha1.Refusal](t, codec.CoreHandlerOptions()...),
	} {
		if err := codec.CheckUnknownName(context.Background(), s.Client(), s.URL, procedure); err == nil {
			t.Errorf("a server %s passes", name)
		}
	}
}

func benchmarkRequest(b *testing.B, contentType string, size int, options ...connect.HandlerOption) {
	item := `{"name":"0123456789012345678901234567890123456789","nested":{"name":"x"}}`
	n := max(size/len(item), 1)
	body := []byte(`{"items":[` + strings.Repeat(item+",", n-1) + item + `]}`)
	if contentType == "application/proto" {
		m := dynamicpb.NewMessage(olderRequest)
		if err := protojson.Unmarshal(body, m); err != nil {
			b.Fatal(err)
		}
		var err error
		if body, err = proto.Marshal(m); err != nil {
			b.Fatal(err)
		}
	}
	h := connect.NewUnaryHandler(procedure, func(context.Context, *connect.Request[dynamicpb.Message]) (*connect.Response[commonv1alpha1.Refusal], error) {
		return connect.NewResponse(&commonv1alpha1.Refusal{}), nil
	}, codec.HandlerOptions(append([]connect.HandlerOption{older()}, options...)...)...)
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	for b.Loop() {
		r := httptest.NewRequest(http.MethodPost, procedure, bytes.NewReader(body))
		r.Header.Set("Content-Type", contentType)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			b.Fatal(w.Code, w.Body.String())
		}
	}
}

// The cost of the refusal: "off" is a handler that reads as before.
func BenchmarkRequest(b *testing.B) {
	for _, c := range []struct {
		name string
		size int
	}{{"small", 100}, {"4MiB", 4 << 20}} {
		for _, contentType := range []string{"application/proto", "application/json"} {
			b.Run(c.name+"/"+contentType[12:]+"/on", func(b *testing.B) { benchmarkRequest(b, contentType, c.size) })
			b.Run(c.name+"/"+contentType[12:]+"/off", func(b *testing.B) { benchmarkRequest(b, contentType, c.size, codec.IgnoreUnknown()) })
		}
	}
}
