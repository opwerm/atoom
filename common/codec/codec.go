// Package codec holds the JSON codec of every Connect handler of atoom: connect-go's own, except that the error of a message it
// cannot read holds no value of that message.
//
// connect-go reads a request before any handler or interceptor, and answers a failure with the text of protojson, which quotes what
// it could not read: a bytes field that is not base64 is quoted whole. Callers and proxies log errors, and a request can hold a PIN,
// a plaintext or a token. So every handler is built with [HandlerOptions]:
//
//	keyv1alpha1connect.NewKeyStoreServiceHandler(s, codec.HandlerOptions(opts...)...)
//
// The binary codec of connect-go needs no replacement: an error of the Protobuf decoder names no value.
package codec

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"atoom.id/common/internal/observed"
)

// The names connect-go registers its JSON codec under: one for each content type it answers.
const (
	nameJSON            = "json"
	nameJSONCharsetUTF8 = "json; charset=utf-8"
)

// HandlerOptions returns the options of a Connect handler: the JSON codecs of this package, the hook of atoom.id/common/observe as the
// outermost interceptor, then the host's own options. A host that registers a codec of its own under one of the JSON names replaces the
// one of this package, and then answers for its errors.
func HandlerOptions(opts ...connect.HandlerOption) []connect.HandlerOption {
	return append([]connect.HandlerOption{
		connect.WithCodec(jsonCodec{nameJSON}),
		connect.WithCodec(jsonCodec{nameJSONCharsetUTF8}),
		connect.WithInterceptors(observed.Interceptor()),
	}, opts...)
}

// JSONClient makes a client speak JSON, as connect.WithProtoJSON does, with the codec of this package: the error of a response it
// cannot read holds no value of the response. A client that speaks the binary protocol, which is the default, needs nothing.
func JSONClient() connect.ClientOption { return connect.WithCodec(jsonCodec{nameJSON}) }

// jsonCodec is the JSON codec of connect-go (codec.go of connectrpc.com/connect, which does not export it) but for the error of
// Unmarshal. The bytes it writes are the same: the tests compare them with those of connect-go.
type jsonCodec struct{ name string }

func (c jsonCodec) Name() string { return c.name }

func (c jsonCodec) Marshal(message any) ([]byte, error) { return c.MarshalAppend(nil, message) }

func (c jsonCodec) MarshalAppend(dst []byte, message any) ([]byte, error) {
	m, ok := message.(proto.Message)
	if !ok {
		return nil, notProto(message)
	}
	return protojson.MarshalOptions{}.MarshalAppend(dst, m)
}

func (c jsonCodec) MarshalStable(message any) ([]byte, error) {
	b, err := c.Marshal(message)
	if err != nil {
		return nil, err
	}
	compacted := bytes.NewBuffer(b[:0])
	if err := json.Compact(compacted, b); err != nil {
		return nil, err
	}
	return compacted.Bytes(), nil
}

func (c jsonCodec) IsBinary() bool { return false }

func (c jsonCodec) Unmarshal(data []byte, message any) error {
	m, ok := message.(proto.Message)
	if !ok {
		return notProto(message)
	}
	if len(data) == 0 {
		return errors.New("zero-length payload is not a valid JSON object")
	}
	// Unknown fields are discarded, as connect-go does: the two sides need not have the same version of the schema.
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(data, m); err != nil {
		// The error is not wrapped: its text, and whatever would unwrap it, quotes the message.
		return fmt.Errorf("unmarshal into %T: %w", message, invalid(err))
	}
	return nil
}

// position finds the line and the column that protojson puts at the start of an error. It is anchored there, so that nothing a
// message holds can be taken for it. protojson writes a space or a no-break space after "proto:".
var position = regexp.MustCompile(`^proto:[ \x{a0}]+(?:syntax error )?\(line ([0-9]+):([0-9]+)\)`)

// invalid is the error of this package for an error of protojson: a fixed text and, where protojson says it, the position.
func invalid(err error) error {
	if at := position.FindStringSubmatch(err.Error()); at != nil {
		return fmt.Errorf("invalid JSON at line %s, column %s", at[1], at[2])
	}
	return errors.New("invalid JSON")
}

func notProto(message any) error { return fmt.Errorf("%T doesn't implement proto.Message", message) }
