package transcribe

import (
	"net/http"

	"connectrpc.com/connect"

	"atoom.id/common/codec"
	"atoom.id/model"
	"atoom.id/transcribe/gen/atoom/transcribe/v1alpha1/transcribev1alpha1connect"
)

// Upload bounds how long a driver waits for the bytes of a recording; its zero value has the defaults of atoom.id/model.
type Upload = model.Upload

// NewHandler returns the path and the handler of a driver's service: the Connect handler with the codecs that echo nothing, behind
// the bounds of the upload, with at most model.ReadMaxBytes of a message unless an option of the host's says otherwise. Every driver
// serves itself through it.
func NewHandler(svc transcribev1alpha1connect.TranscribeServiceHandler, upload Upload, opts ...connect.HandlerOption) (string, http.Handler) {
	path, h := transcribev1alpha1connect.NewTranscribeServiceHandler(svc, codec.HandlerOptions(append([]connect.HandlerOption{connect.WithReadMaxBytes(model.ReadMaxBytes)}, opts...)...)...)
	return path, model.LimitUpload(upload, transcribev1alpha1connect.TranscribeServiceTranscribeProcedure, h)
}
