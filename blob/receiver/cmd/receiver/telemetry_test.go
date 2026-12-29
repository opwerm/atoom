package main

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"

	"connectrpc.com/connect"

	blobv1alpha1 "atoom.id/blob/gen/atoom/blob/v1alpha1"
	"atoom.id/blob/gen/atoom/blob/v1alpha1/blobv1alpha1connect"
	"atoom.id/otel/oteltest"
	atoomsocket "atoom.id/socket"
	"atoom.id/socket/sockettest"
)

// free is a loopback address that nothing listens on now.
func free(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	return address
}

func TestTheTelemetryOfTheProgram(t *testing.T) {
	const canary = "canary-5d1e0a7c"
	server, machines := sockettest.NewCA(t, "server CA"), sockettest.NewCA(t, "trust domain CA")
	cert, key := server.ServerFiles(t, "127.0.0.1")
	leaf := t.TempDir()
	clientCert, clientKey := filepath.Join(leaf, "tls.crt"), filepath.Join(leaf, "tls.key")
	machines.Issue(t, sockettest.Leaf{Client: true, URIs: []string{"spiffe://home.example/host/node-1"}}).Write(t, clientCert, clientKey)
	oteltest.Check(t, oteltest.Program{
		Service: "atoom-blob-receiver", Procedure: "atoom.blob.v1alpha1.BlobService/Create", Line: "receiver: a file arrived",
		Canary: canary,
		Start: func(t *testing.T, dir string) oteltest.Run {
			root := filepath.Join(dir, "root")
			if err := os.Mkdir(root, 0o700); err != nil {
				t.Fatal(err)
			}
			address := free(t)
			return oteltest.Run{
				Args: []string{"serve", "--root", root, "--listen", address, "--tls-cert", cert, "--tls-key", key,
					"--spiffe-trust-domain", "home.example", "--spiffe-bundle", machines.File()},
				Ready: func() bool {
					c, err := net.Dial("tcp", address)
					if err != nil {
						return false
					}
					_ = c.Close()
					return true
				},
				Call: func(ctx context.Context) error {
					client, err := atoomsocket.DialTLS(atoomsocket.DialConfig{Address: address, CAFile: server.File(),
						CertFile: clientCert, KeyFile: clientKey})
					if err != nil {
						return err
					}
					defer client.CloseIdleConnections()
					_, err = blobv1alpha1connect.NewBlobServiceClient(client, "https://receiver").Create(ctx,
						connect.NewRequest(&blobv1alpha1.CreateRequest{Path: canary, Data: []byte(canary)}))
					return err
				},
			}
		},
	})
}
