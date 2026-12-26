package embed_test

import (
	"net/http"
	"net/http/httptest"

	"atoom.id/embed/gen/atoom/embed/v1alpha1/embedv1alpha1connect"
)

// serve puts a driver's handler behind a real server, and returns a client of it.
func serve(h http.Handler) (embedv1alpha1connect.EmbedServiceClient, func()) {
	srv := httptest.NewServer(h)
	return embedv1alpha1connect.NewEmbedServiceClient(srv.Client(), srv.URL), srv.Close
}
