package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/common/call"
	"atoom.id/largefile"
	largefilev1alpha1 "atoom.id/largefile/gen/atoom/largefile/v1alpha1"
	"atoom.id/largefile/gen/atoom/largefile/v1alpha1/largefilev1alpha1connect"
	atoomsocket "atoom.id/socket"
)

// TestTheProgramDeletesOnlyWithTheFlag runs the program with and without --allow-delete.
func TestTheProgramDeletesOnlyWithTheFlag(t *testing.T) {
	for name, flags := range map[string][]string{"without": nil, "with": {"--allow-delete"}} {
		t.Run(name, func(t *testing.T) {
			// A UNIX socket path holds about 108 bytes.
			dir, err := os.MkdirTemp("", "fsdel")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(dir) })
			socket, root := filepath.Join(dir, "s"), filepath.Join(dir, "root")
			if err := os.Mkdir(root, 0o750); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			var stderr bytes.Buffer
			done := make(chan int, 1)
			args := append([]string{"serve", "--socket", socket, "--root", root, "--allow-memory-read-by-same-user"}, flags...)
			go func() { done <- run(ctx, args, &stderr, &stderr) }()
			defer func() {
				cancel()
				if code := <-done; code != 0 {
					t.Errorf("the status %d: %s", code, stderr.String())
				}
			}()
			for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				if c, err := net.Dial("unix", socket); err == nil {
					_ = c.Close()
					break
				}
				if time.Now().After(end) {
					t.Fatal("no socket")
				}
			}
			hc := atoomsocket.Client(socket)
			defer hc.CloseIdleConnections()
			files := largefilev1alpha1connect.NewLargeFileServiceClient(hc, "http://largefile", call.ClientOptions()...)
			deletes := largefilev1alpha1connect.NewLargeFileDeleteServiceClient(hc, "http://largefile", call.ClientOptions()...)
			f := largefile.File{Path: "a", Size: 1, SHA256: sha256.Sum256([]byte("x"))}
			if err := largefile.Put(context.Background(), files, f, strings.NewReader("x")); err != nil {
				t.Fatal(err)
			}
			_, err = deletes.Delete(context.Background(), connect.NewRequest(&largefilev1alpha1.DeleteRequest{Path: "a"}))
			_, there := os.Stat(filepath.Join(root, "a"))
			switch {
			case flags == nil && (connect.CodeOf(err) != connect.CodeUnimplemented || there != nil):
				t.Errorf("a delete that was not asked for: %v, the file: %v", err, there)
			case flags != nil && (err != nil || !os.IsNotExist(there)):
				t.Errorf("a delete: %v, the file: %v", err, there)
			}
		})
	}
}
