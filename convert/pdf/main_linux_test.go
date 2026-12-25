//go:build linux

package pdf_test

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"atoom.id/convert"
	"atoom.id/convert/conformance"
	convertv1alpha1 "atoom.id/convert/gen/atoom/convert/v1alpha1"
	"atoom.id/convert/pdf"
)

// The tests start the built programs as children: built as released, without cgo (so that a child confines itself) and without the
// race detector (whose shadow memory no limit on data would hold).
var driverBin, standInBin string

func TestMain(m *testing.M) {
	// This test binary is never a child itself: the drivers of the tests name the built programs.
	dir, err := os.MkdirTemp("", "atoom-pdf-test-*")
	if err != nil {
		panic(err)
	}
	driverBin, standInBin = filepath.Join(dir, "pdf"), filepath.Join(dir, "standin")
	for out, pkg := range map[string]string{driverBin: "./cmd/pdf", standInBin: "./testdata/standin"} {
		cmd := exec.Command("go", "build", "-o", out, pkg) //nolint:gosec // this module's own programs
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			_ = os.RemoveAll(dir)
			panic("cannot build " + pkg)
		}
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// logs collects what a driver logs.
type logs struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

type driver struct {
	*pdf.Driver
	client conformance.Client
	logs   *logs
}

// start makes a driver whose children are program, and serves it in this process.
func start(t *testing.T, program string, change func(*pdf.Options)) driver {
	t.Helper()
	l := &logs{}
	opts := pdf.Options{Limits: pdf.DefaultLimits(), Child: []string{program}, Scratch: t.TempDir(), Logger: slog.New(slog.NewTextHandler(l, nil))}
	if change != nil {
		change(&opts)
	}
	d, err := pdf.New(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	path, h := d.Handler()
	client, stop := conformance.InProcess(path, h)
	t.Cleanup(func() {
		stop()
		if err := d.Close(); err != nil {
			t.Error(err)
		}
	})
	return driver{d, client, l}
}

func (d driver) convert(t *testing.T, data []byte) (*convertv1alpha1.ConvertResponse, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	src := &convertv1alpha1.Source{Size: uint64(len(data)), MediaType: pdf.MediaType}
	return convert.Send(ctx, d.client, src, bytes.NewReader(data))
}

// answered converts and fails the test on a refusal.
func (d driver) answered(t *testing.T, data []byte) *convertv1alpha1.ConvertResponse {
	t.Helper()
	res, err := d.convert(t, data)
	if err != nil {
		t.Fatalf("refused: %v", err)
	}
	return res
}

// refused converts and fails the test unless the refusal has the reason.
func (d driver) refused(t *testing.T, data []byte, want string) {
	t.Helper()
	res, err := d.convert(t, data)
	if err == nil {
		t.Fatalf("an answer (%d pieces), want %s", len(res.GetPieces()), want)
	}
	if _, reason := convert.Classify(err); reason != want {
		t.Fatalf("refused with %q (%v), want %s", reason, err, want)
	}
}

// pieces is the text of an answer by page, as "1:text 3:text".
func pieces(res *convertv1alpha1.ConvertResponse) string {
	var out []string
	for _, p := range res.GetPieces() {
		out = append(out, fmt.Sprintf("%d:%s", p.GetPage(), strings.TrimSpace(p.GetText())))
	}
	return strings.Join(out, " ")
}
