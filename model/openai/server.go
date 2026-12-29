package openai

import (
	"net/http"
	"strings"

	"atoom.id/model"
)

// Server is another server of a driver than its model's, such as one that finds the blocks of a page, reached with the walls of
// [Client]: the same forms of an address and rules of the reach, a new connection for each request, no proxy, no redirect.
type Server struct {
	HTTP *http.Client
	// URL is where the request goes.
	URL string
	// Destination is the host and port, or "unix socket", as a driver's capabilities show it.
	Destination string
}

// NewServer is the server at address for the requests of /v1/path. It opens no connection. The errors begin with "openai:" and
// hold nothing of the address.
func NewServer(address string, reach model.Reach, allowPlainHTTP bool, path string) (*Server, error) {
	e, err := Options{Address: address, Reach: reach, AllowPlainHTTP: allowPlainHTTP}.endpoint()
	if err != nil {
		return nil, err
	}
	return &Server{
		HTTP: client(e), URL: strings.TrimSuffix(e.url, "/chat/completions") + "/" + path, Destination: e.destination,
	}, nil
}
