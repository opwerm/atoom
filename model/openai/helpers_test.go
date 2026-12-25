package openai_test

import (
	"log/slog"

	"connectrpc.com/connect"

	modelv1alpha1 "atoom.id/model/gen/atoom/model/v1alpha1"
)

func discard() *slog.Logger { return slog.New(slog.DiscardHandler) }

func request() *connect.Request[modelv1alpha1.CapabilitiesRequest] {
	return connect.NewRequest(&modelv1alpha1.CapabilitiesRequest{})
}
