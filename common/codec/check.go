package codec

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	commonv1alpha1 "atoom.id/common/gen/atoom/common/v1alpha1"
)

// canary is the value of the malformed request of CheckNoEcho: made up, and found in no honest answer.
const canary = "atoom-made-up-secret!"

// The name and the field number of the requests of CheckUnknownName, which no contract declares.
const (
	madeUpName                     = "atoom_made_up_name"
	madeUpNumber  protowire.Number = 18999
	madeUpRequest                  = `{"` + madeUpName + `":"` + canary + `"}`
)

// CheckUnknownName sends requests that hold what no contract declares, and fails unless each is answered with the refusal of record
// 0104: invalid_argument, reason "unknown_name", the place in field_path, and no value of the request. It is a case for the
// conformance kits, for a contract that refuses such a request. procedure is the generated constant, "/package.Service/Method", of
// a unary method.
//
// One request is JSON with a name at the top, one is binary with a field at the top, and one is JSON with a name inside a nested
// message. The nested one goes to procedure when its request holds a message, else to another unary method of the service that does
// and that the server serves to this client. It is left out when there is no such method, and when this program does not link the
// generated package of the contract.
func CheckUnknownName(ctx context.Context, client connect.HTTPClient, baseURL, procedure string) error {
	base := strings.TrimRight(baseURL, "/")
	top, err := askUnknown(ctx, client, base+procedure, "application/json", []byte(madeUpRequest))
	if err == nil {
		err = top.refused(madeUpName)
	}
	if err != nil {
		return fmt.Errorf("a JSON request with an unknown name: %w", err)
	}
	binary := protowire.AppendString(protowire.AppendTag(nil, madeUpNumber, protowire.BytesType), canary)
	inBinary, err := askUnknown(ctx, client, base+procedure, "application/proto", binary)
	if err == nil {
		err = inBinary.refused(strconv.Itoa(int(madeUpNumber)))
	}
	if err != nil {
		return fmt.Errorf("a binary request with an unknown field: %w", err)
	}
	for _, p := range nestedProbes(procedure) {
		nested, err := askUnknown(ctx, client, base+p.procedure, "application/json", []byte(p.body))
		if err != nil {
			return fmt.Errorf("a JSON request with an unknown name in a nested message: %w", err)
		}
		// Another method may not be served here, or not to this client.
		if p.procedure != procedure && slices.Contains([]int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusNotImplemented}, nested.status) {
			continue
		}
		if err := nested.refused(p.place); err != nil {
			return fmt.Errorf("a JSON request with an unknown name in a nested message, to %s: %w", p.procedure, err)
		}
		return nil
	}
	return nil
}

// unknownAnswer is the HTTP answer to a request of CheckUnknownName.
type unknownAnswer struct {
	status int
	body   []byte
}

func askUnknown(ctx context.Context, client connect.HTTPClient, url, contentType string, body []byte) (unknownAnswer, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return unknownAnswer{}, err
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Connect-Protocol-Version", "1")
	res, err := client.Do(req)
	if err != nil {
		return unknownAnswer{}, err
	}
	defer func() { _ = res.Body.Close() }()
	answer, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return unknownAnswer{}, fmt.Errorf("read the answer: %w", err)
	}
	return unknownAnswer{res.StatusCode, answer}, nil
}

// refused holds an answer to the refusal with the place.
func (a unknownAnswer) refused(place string) error {
	if bytes.Contains(a.body, []byte("made-up")) {
		return fmt.Errorf("the answer holds a value of the request (status %d)", a.status)
	}
	var e struct {
		Code    string `json:"code"`
		Details []struct {
			Type  string `json:"type"`
			Value string `json:"value"`
		} `json:"details"`
	}
	if a.status == http.StatusBadRequest && json.Unmarshal(a.body, &e) == nil && e.Code == connect.CodeInvalidArgument.String() {
		for _, d := range e.Details {
			raw, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(d.Value, "="))
			r := &commonv1alpha1.Refusal{}
			if d.Type != string(r.ProtoReflect().Descriptor().FullName()) || err != nil || proto.Unmarshal(raw, r) != nil {
				continue
			}
			if r.GetReason() == ReasonUnknownName && r.GetFieldPath() == place {
				return nil
			}
		}
	}
	return fmt.Errorf("status %d, want 400, invalid_argument, the reason %s and the field_path %q: %s", a.status, ReasonUnknownName, place, a.body)
}

// nestedProbe is a JSON request with an unknown name inside a message, and the place of that name.
type nestedProbe struct{ procedure, body, place string }

// nestedProbes are those of procedure and of the other unary methods of its service, procedure first.
func nestedProbes(procedure string) []nestedProbe {
	name := protoreflect.FullName(strings.Replace(strings.TrimPrefix(procedure, "/"), "/", ".", 1))
	d, err := protoregistry.GlobalFiles.FindDescriptorByName(name)
	if err != nil {
		return nil
	}
	first, ok := d.(protoreflect.MethodDescriptor)
	if !ok {
		return nil
	}
	methods := []protoreflect.MethodDescriptor{first}
	all := first.Parent().(protoreflect.ServiceDescriptor).Methods()
	for i := range all.Len() {
		if m := all.Get(i); m.Name() != first.Name() {
			methods = append(methods, m)
		}
	}
	var out []nestedProbe
	for _, m := range methods {
		if m.IsStreamingClient() || m.IsStreamingServer() {
			continue
		}
		if body, place, ok := nestedRequest(m.Input()); ok {
			out = append(out, nestedProbe{"/" + string(m.Parent().FullName()) + "/" + string(m.Name()), body, place})
		}
	}
	return out
}

// nestedRequest is a JSON message of md with an unknown name inside the first of its fields that holds a message.
func nestedRequest(md protoreflect.MessageDescriptor) (body, place string, ok bool) {
	fields := md.Fields()
	for i := range fields.Len() {
		fd := fields.Get(i)
		value := fd
		if fd.IsMap() {
			value = fd.MapValue()
		}
		// The well-known types have a JSON form of their own, in which a name is data.
		if value.Kind() != protoreflect.MessageKind || value.Message().ParentFile().Package() == "google.protobuf" {
			continue
		}
		inner, place := madeUpRequest, string(fd.Name())
		switch {
		case fd.IsMap():
			key := "1"
			if fd.MapKey().Kind() == protoreflect.BoolKind {
				key = "true"
			}
			inner, place = `{"`+key+`":`+inner+`}`, place+".*"
		case fd.IsList():
			inner, place = `[`+inner+`]`, place+".0"
		}
		return `{"` + fd.JSONName() + `":` + inner + `}`, place + "." + madeUpName, true
	}
	return "", "", false
}

// CheckNoEcho sends one malformed JSON request to a unary procedure and fails when the answer holds the value that was sent, or when
// the request is not refused as invalid_argument. It is the case of the conformance kits: the request is a JSON string where the
// message belongs, which no procedure reads, so it works for every contract and for a server in any language. procedure is the
// generated constant, "/package.Service/Method".
func CheckNoEcho(ctx context.Context, client connect.HTTPClient, baseURL, procedure string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(baseURL, "/")+procedure, strings.NewReader(`"`+canary+`"`))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connect-Protocol-Version", "1")
	res, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("a malformed JSON request: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	answer, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("a malformed JSON request: read the answer: %w", err)
	}
	// The answer is not quoted here when it holds the value: the kit must not repeat what it forbids.
	if strings.Contains(string(answer), "made-up") {
		return fmt.Errorf("the answer to a malformed JSON request holds a value of the request (status %d)", res.StatusCode)
	}
	if res.StatusCode != http.StatusBadRequest || !strings.Contains(string(answer), `"invalid_argument"`) {
		return fmt.Errorf("a malformed JSON request: status %d, want 400 and invalid_argument: %s", res.StatusCode, answer)
	}
	return nil
}
