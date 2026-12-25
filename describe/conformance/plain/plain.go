// Package plain is a driver of the describe port for TESTS ONLY. It asks no model: what it says of a picture is its width and
// height. It exists to run every case of the conformance kit, to show how a driver uses the port and the gate, and to give a host's
// tests a driver with no dependency and no model.
package plain

import (
	"context"
	"fmt"
	"net/http"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	"atoom.id/describe"
	describev1alpha1 "atoom.id/describe/gen/atoom/describe/v1alpha1"
	"atoom.id/describe/gen/atoom/describe/v1alpha1/describev1alpha1connect"
	"atoom.id/model"
	"atoom.id/model/picture"
)

const (
	version = "plain-1"
	build   = "plain/1"
)

// DefaultLimits are the limits of the test driver.
func DefaultLimits() *describev1alpha1.Limits {
	return &describev1alpha1.Limits{
		PictureBytes: 8 << 20, PicturePixels: 16 << 20, SendPixelsSide: 1024, DescriptionBytes: 4 << 10, TextSeenBytes: 16 << 10,
		OutputTokens: 1024, WallMs: 30_000, Concurrency: 2,
	}
}

// Driver is the test driver.
type Driver struct {
	describev1alpha1connect.UnimplementedDescribeServiceHandler
	limits *describev1alpha1.Limits
	reach  model.Reach
	gate   *model.Gate
}

var _ describev1alpha1connect.DescribeServiceHandler = (*Driver)(nil)

// New makes a driver under limits. reach is the one it claims: it sends nothing anywhere, and a test says another one than
// REACH_MACHINE to see a call that may not travel refused.
func New(limits *describev1alpha1.Limits, reach describev1alpha1.Reach) (*Driver, error) {
	if reach == describev1alpha1.Reach_REACH_UNSPECIFIED {
		reach = describev1alpha1.Reach_REACH_MACHINE
	}
	gate, err := model.NewGate(model.GateConfig{
		Pictures: true, Reach: model.Reach(reach),
		Limits: model.Limits{
			TextBytes: 2 * describe.MaxHintsBytes, OutputTokens: limits.GetOutputTokens(), AnswerBytes: limits.GetDescriptionBytes(),
			WallMs: limits.GetWallMs(), Concurrency: limits.GetConcurrency(), Pictures: 1, PictureBytes: limits.GetPictureBytes(),
			PicturePixels: limits.GetPicturePixels(), SendPixelsSide: limits.GetSendPixelsSide(),
		},
	})
	if err != nil {
		return nil, err
	}
	return &Driver{limits: proto.CloneOf(limits), reach: model.Reach(reach), gate: gate}, nil
}

// Handler returns the path and the handler of the service, for a server or socket.InProcess.
func (d *Driver) Handler() (string, http.Handler) { return describe.NewHandler(d, model.Upload{}) }

func engine() model.Engine {
	return model.Engine{Name: "plain", Version: "1", Model: "none", Service: "local", Instructions: version, Generated: true}
}

// Capabilities says what the driver takes.
func (d *Driver) Capabilities(context.Context, *connect.Request[describev1alpha1.CapabilitiesRequest]) (*connect.Response[describev1alpha1.CapabilitiesResponse], error) {
	return connect.NewResponse(&describev1alpha1.CapabilitiesResponse{
		PictureTypes: picture.Types(), Languages: []string{"en"}, Engine: describe.EngineProto(engine()), Build: build,
		Limits: proto.CloneOf(d.limits),
		Data:   describe.DataFlowProto(model.DataFlow{Reach: d.reach, Destination: "none"}),
	}), nil
}

// Describe takes one picture.
func (d *Driver) Describe(ctx context.Context, stream *connect.ClientStream[describev1alpha1.DescribeRequest]) (*connect.Response[describev1alpha1.DescribeResponse], error) {
	call, err := describe.Start(ctx, stream, []string{"en"})
	if err != nil {
		return nil, err
	}
	task := call.Task("", version, 1, "")
	res, err := model.Do(ctx, d.gate, task, call.Chunks, func(_ context.Context, q *model.Question) (*describev1alpha1.DescribeResponse, error) {
		p := q.Parts[0].Picture
		text := fmt.Sprintf("a picture of %d by %d pixels", p.Width, p.Height)
		var in, out uint64
		usage := model.Usage{InputTokens: &in, OutputTokens: &out}
		return call.Response(text, "", d.limits.GetTextSeenBytes(), false, engine(), build, usage, q.Shrunk), nil
	})
	if err != nil {
		return nil, describe.Refusal(err)
	}
	return connect.NewResponse(res), nil
}
