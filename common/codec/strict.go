package codec

import (
	"fmt"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"atoom.id/common/internal/unknown"
)

// ReasonUnknownName is the reason of the Refusal of a request that holds a field or an enum value that the contract does not
// declare (record 0104). The code is invalid_argument, and the field_path is the place: in JSON the place of the message and the
// unknown name, the name only when it is made of letters, digits and "_", does not begin with a digit and is at most 64 long; in binary the place of the message
// and the number of the field; for an enum value the place of the field. Never a value.
const ReasonUnknownName = unknown.Reason

// CoreHandlerOptions returns the options of a handler of a contract that does not break (record 0079), atoom.key.v1alpha1 and
// atoom.seal.v1alpha1: those of [HandlerOptions], but a request is read as it was before record 0104, and what it does not declare
// is left aside. A host switches the refusal on with [RefuseUnknown].
func CoreHandlerOptions(opts ...connect.HandlerOption) []connect.HandlerOption {
	return HandlerOptions(append([]connect.HandlerOption{IgnoreUnknown()}, opts...)...)
}

// RefuseUnknown is the switch of a host that wants a request with an unknown name refused where it is not by itself: on a handler
// of [CoreHandlerOptions]. It does so by its codecs, so it replaces a codec that the host registered before it under "proto",
// "json" or "json; charset=utf-8", and the last of RefuseUnknown, [IgnoreUnknown] and such a codec wins.
func RefuseUnknown() connect.HandlerOption {
	return connect.WithHandlerOptions(
		connect.WithCodec(strictJSONCodec{jsonCodec{nameJSON}}),
		connect.WithCodec(strictJSONCodec{jsonCodec{nameJSONCharsetUTF8}}),
		connect.WithCodec(protoCodec{}),
	)
}

// IgnoreUnknown is the switch of a host that wants an unknown name left aside, as it was before record 0104: for its callers that
// are updated before its servers. The handler then runs for a request that asked for more than it does. It is for a handler built
// with [HandlerOptions] or [CoreHandlerOptions]: its codecs leave a note for the interceptor of those, which takes it out of the
// message again.
func IgnoreUnknown() connect.HandlerOption {
	return connect.WithHandlerOptions(
		connect.WithCodec(lenientJSONCodec{jsonCodec{nameJSON}}),
		connect.WithCodec(lenientJSONCodec{jsonCodec{nameJSONCharsetUTF8}}),
		connect.WithCodec(lenientProtoCodec{}),
	)
}

// strictJSONCodec is the JSON codec of a handler: it notes the place of a name that the message does not declare, and the
// interceptor refuses the request. The codec itself does not fail for it, as connect-go would answer without a Refusal.
type strictJSONCodec struct{ jsonCodec }

func (c strictJSONCodec) Unmarshal(data []byte, message any) error {
	m, ok := message.(proto.Message)
	if !ok || len(data) == 0 {
		return c.jsonCodec.Unmarshal(data, message)
	}
	// A request that the contract declares whole is read once, as before.
	if readWhole(data, m) {
		return nil
	}
	if err := c.jsonCodec.Unmarshal(data, message); err != nil {
		return err
	}
	unknown.Found(data, m)
	return nil
}

// readWhole reads data into m when m declares all of it. When it does not, what was decoded before the reading stopped is cleared as
// far as m holds it: the next reading starts anew, and would leave the octets of the bytes fields behind.
func readWhole(data []byte, m proto.Message) bool {
	if (protojson.UnmarshalOptions{}).Unmarshal(data, m) == nil {
		return true
	}
	unknown.Wipe(m.ProtoReflect())
	return false
}

// lenientJSONCodec reads as a client does, and notes that nothing is to be looked for.
type lenientJSONCodec struct{ jsonCodec }

func (c lenientJSONCodec) Unmarshal(data []byte, message any) error {
	if err := c.jsonCodec.Unmarshal(data, message); err != nil {
		return err
	}
	unknown.Ignore(message.(proto.Message))
	return nil
}

// protoCodec is the binary codec of connect-go, which does not export it. The interceptor finds what a message does not declare.
type protoCodec struct{}

func (protoCodec) Name() string   { return "proto" }
func (protoCodec) IsBinary() bool { return true }

func (c protoCodec) Marshal(message any) ([]byte, error) { return c.MarshalAppend(nil, message) }

func (protoCodec) MarshalAppend(dst []byte, message any) ([]byte, error) {
	m, ok := message.(proto.Message)
	if !ok {
		return nil, notProto(message)
	}
	return proto.MarshalOptions{}.MarshalAppend(dst, m)
}

func (protoCodec) MarshalStable(message any) ([]byte, error) {
	m, ok := message.(proto.Message)
	if !ok {
		return nil, notProto(message)
	}
	return proto.MarshalOptions{Deterministic: true}.Marshal(m)
}

func (protoCodec) Unmarshal(data []byte, message any) error {
	m, ok := message.(proto.Message)
	if !ok {
		return notProto(message)
	}
	if err := proto.Unmarshal(data, m); err != nil {
		return fmt.Errorf("unmarshal into %T: %w", message, err)
	}
	return nil
}

// lenientProtoCodec is protoCodec, and notes that nothing is to be looked for.
type lenientProtoCodec struct{ protoCodec }

func (c lenientProtoCodec) Unmarshal(data []byte, message any) error {
	if err := c.protoCodec.Unmarshal(data, message); err != nil {
		return err
	}
	unknown.Ignore(message.(proto.Message))
	return nil
}
