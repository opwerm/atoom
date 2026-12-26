//go:build linux

package pdf_test

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"atoom.id/convert"
	"atoom.id/convert/conformance"
	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
	"atoom.id/convert/pdf"
)

// serve starts a built driver on a socket of its own and returns a client of it.
func serve(t *testing.T, program string) conformance.Client {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "atoom-pdf-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "s")
	cmd := exec.Command(program, "serve", "--socket", socket, "--scratch", t.TempDir()) //nolint:gosec // a built driver
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		if err := cmd.Wait(); err != nil {
			t.Error(err)
		}
	})
	for start := time.Now(); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(socket); err == nil {
			return conformance.Dial(socket)
		}
		if time.Since(start) > time.Minute {
			t.Fatal("the socket did not appear")
		}
	}
}

// textOf is what an answer says of the text of a file: everything but the build, the marks and the echo of first_page, which an
// earlier build does not have. A refusal is its reason.
func textOf(t *testing.T, client conformance.Client, data []byte) (*convertv1alpha1.ConvertResponse, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	res, err := convert.Send(ctx, client, &convertv1alpha1.Source{Size: uint64(len(data)), MediaType: pdf.MediaType}, bytes.NewReader(data))
	if err != nil {
		_, reason := convert.Classify(err)
		return nil, reason
	}
	res.Build, res.PicturePages, res.PictureTextPages = "", nil, nil
	res.Extent.MarksCut, res.Extent.FirstPage = false, 0
	return res, ""
}

// For a source without the new fields, the text of a file is what an earlier build gives, byte for byte. It is run by hand:
// ATOOM_PDF_OLD is the earlier program, and ATOOM_PDF_FILES a directory of made-up files.
func TestTheTextIsThatOfAnEarlierBuild(t *testing.T) {
	old, files := os.Getenv("ATOOM_PDF_OLD"), os.Getenv("ATOOM_PDF_FILES")
	if old == "" || files == "" {
		t.Skip("run by hand, with ATOOM_PDF_OLD and ATOOM_PDF_FILES")
	}
	names, err := filepath.Glob(filepath.Join(files, "*.pdf"))
	if err != nil || len(names) == 0 {
		t.Fatal("no files", err)
	}
	before, after := serve(t, old), serve(t, driverBin)
	answers, refusals := 0, 0
	for _, name := range names {
		data, err := os.ReadFile(name) //nolint:gosec // the test's own files
		if err != nil {
			t.Fatal(err)
		}
		want, wantReason := textOf(t, before, data)
		got, gotReason := textOf(t, after, data)
		if wantReason != gotReason || !proto.Equal(want, got) {
			t.Errorf("%s: %q %.600s\nan earlier build %q %.600s", filepath.Base(name), gotReason, got.String(), wantReason, want.String())
		}
		if got != nil {
			answers++
		} else {
			refusals++
		}
	}
	t.Logf("%d files: %d answers, %d refusals", len(names), answers, refusals)
}
