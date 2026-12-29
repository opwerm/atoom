package receiver_test

import (
	"bytes"
	"context"
	"crypto/sha512"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect"

	blobv1alpha1 "atoom.id/blob/gen/atoom/blob/v1alpha1"
	"atoom.id/blob/gen/atoom/blob/v1alpha1/blobv1alpha1connect"
	"atoom.id/blob/receiver"
	"atoom.id/common/refusal"
	"atoom.id/socket"
	"atoom.id/socket/sockettest"
	"atoom.id/socket/spiffe"
)

// The receiver over a real TCP listener on the loopback, with certificates made here (record 0089, points 9 and 10).

const td = "home.example"

type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

type server struct {
	addr, root string
	server, td *sockettest.CA
	logs       *logBuffer
}

func start(t *testing.T) server {
	t.Helper()
	n := server{root: t.TempDir(), server: sockettest.NewCA(t, "server CA"), td: sockettest.NewCA(t, "trust domain CA"), logs: &logBuffer{}}
	if err := os.Chmod(n.root, 0o750); err != nil { //nolint:gosec // the mode the receiver asks for
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(n.logs, nil))
	ctx, cancel := context.WithCancel(context.Background())
	v, err := spiffe.New(ctx, spiffe.Options{TrustDomain: td, Forms: spiffe.FormHost, BundleFile: n.td.File()})
	if err != nil {
		t.Fatal(err)
	}
	s, err := receiver.New(receiver.Options{Root: n.root, Logger: log})
	if err != nil {
		t.Fatal(err)
	}
	cert, key := n.server.ServerFiles(t, "127.0.0.1")
	bound, err := socket.ListenTLS(socket.TLSConfig{
		Listen: "127.0.0.1:0", CertFile: cert, KeyFile: key, Authenticator: socket.SPIFFEAuthenticator(v), Allow: s.Allow(), Logger: log,
	})
	if err != nil {
		t.Fatal(err)
	}
	n.addr = bound.Addr().String()
	path, h := s.Handler()
	done := make(chan error, 1)
	go func() { done <- bound.Serve(ctx, path, h) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
		_ = s.Close()
	})
	return n
}

// client is a sender that presents a certificate of ca with the leaf's names and times.
func (n server) client(t *testing.T, ca *sockettest.CA, l sockettest.Leaf) blobv1alpha1connect.BlobServiceClient {
	t.Helper()
	return blobv1alpha1connect.NewBlobServiceClient(n.httpClient(t, ca, l), "https://receiver")
}

func (n server) httpClient(t *testing.T, ca *sockettest.CA, l sockettest.Leaf) *http.Client {
	t.Helper()
	dir := t.TempDir()
	cert, key := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	l.Client = true
	ca.Issue(t, l).Write(t, cert, key)
	hc, err := socket.DialTLS(socket.DialConfig{Address: n.addr, CAFile: n.server.File(), CertFile: cert, KeyFile: key})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hc.CloseIdleConnections)
	return hc
}

func (n server) machine(t *testing.T, name string) blobv1alpha1connect.BlobServiceClient {
	t.Helper()
	return n.client(t, n.td, sockettest.Leaf{URIs: []string{"spiffe://" + td + "/host/" + name}})
}

func create(c blobv1alpha1connect.BlobServiceClient, path, data string) (string, error) {
	res, err := c.Create(context.Background(), connect.NewRequest(&blobv1alpha1.CreateRequest{Path: path, Data: []byte(data)}))
	if err != nil {
		return "", err
	}
	return res.Msg.GetEtag(), nil
}

func wantRefusal(t *testing.T, what string, err error, code connect.Code, reason string) {
	t.Helper()
	got, _ := refusal.Reason(err)
	if err == nil || connect.CodeOf(err) != code || got != reason {
		t.Errorf("%s: %v (reason %q); want %v / %s", what, err, got, code, reason)
	}
}

func (n server) read(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(n.root, name)) //nolint:gosec // below the test's own directory
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestAMachineAddsBelowItsOwnName(t *testing.T) {
	n := start(t)
	one, two := n.machine(t, "node-1"), n.machine(t, "node-2")
	tag, err := create(one, "audit/0001", "the content of a file")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha512.Sum384([]byte("the content of a file"))
	if tag != hex.EncodeToString(sum[:]) {
		t.Fatalf("the etag %q is not the SHA-384 of the bytes", tag)
	}
	// The same path of another machine is another file.
	if _, err := create(two, "audit/0001", "other"); err != nil {
		t.Fatal(err)
	}
	// Another machine's folder, asked for by its name, is a folder below one's own.
	if _, err := create(two, "node-1/audit/0001", "other"); err != nil {
		t.Fatal(err)
	}
	if got := n.read(t, "node-1/audit/0001"); got != "the content of a file" {
		t.Fatalf("node-1 has %q", got)
	}
	if got := n.read(t, "node-2/node-1/audit/0001"); got != "other" {
		t.Fatalf("node-2 has %q", got)
	}
	for _, name := range []string{"node-1", "node-1/audit", "node-1/audit/0001"} {
		fi, err := os.Stat(filepath.Join(n.root, name))
		if err != nil {
			t.Fatal(err)
		}
		want := os.FileMode(0o750)
		if !fi.IsDir() {
			want = 0o640
		}
		if fi.Mode().Perm() != want {
			t.Errorf("%s has mode %o, want %o", name, fi.Mode().Perm(), want)
		}
	}
	if log := n.logs.String(); !strings.Contains(log, "machine=node-1") || strings.Contains(log, "the content") || strings.Contains(log, "0001") {
		t.Fatalf("the log names the machine, and no path or content:\n%s", log)
	}
}

func TestTheSameNameIsTakenOrDiffersAndNothingIsReplaced(t *testing.T) {
	n := start(t)
	c := n.machine(t, "node-1")
	if _, err := create(c, "log/a", "first"); err != nil {
		t.Fatal(err)
	}
	for what, r := range map[string]struct {
		data   string
		code   connect.Code
		reason string
	}{
		"the same bytes":                {"first", connect.CodeAlreadyExists, "taken"},
		"other bytes":                   {"other", connect.CodeFailedPrecondition, "differs"},
		"other bytes of another length": {"first and more", connect.CodeFailedPrecondition, "differs"},
		"no bytes":                      {"", connect.CodeFailedPrecondition, "differs"},
	} {
		_, err := create(c, "log/a", r.data)
		wantRefusal(t, what, err, r.code, r.reason)
		if p, _ := refusal.FieldPath(err); p != "path" {
			t.Errorf("%s: the field is %q", what, p)
		}
	}
	if got := n.read(t, "node-1/log/a"); got != "first" {
		t.Fatalf("the file holds %q", got)
	}
	entries, err := os.ReadDir(filepath.Join(n.root, "node-1/log"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("temporary files were left: %v %v", entries, err)
	}
}

func TestOfRacingSendersOneWins(t *testing.T) {
	n := start(t)
	c := n.machine(t, "node-1")
	var wg sync.WaitGroup
	errs := make([]error, 16)
	for i := range errs {
		wg.Go(func() { _, errs[i] = create(c, "log/race", fmt.Sprintf("writer %d", i)) })
	}
	wg.Wait()
	won := 0
	for i, err := range errs {
		if err == nil {
			won++
			if got := n.read(t, "node-1/log/race"); got != fmt.Sprintf("writer %d", i) {
				t.Errorf("writer %d was told it won, and the file holds %q", i, got)
			}
			continue
		}
		wantRefusal(t, "a loser", err, connect.CodeFailedPrecondition, "differs")
	}
	if won != 1 {
		t.Fatalf("%d writers won", won)
	}
}

func TestPutGetAndListAreRefusedForEveryPath(t *testing.T) {
	n := start(t)
	c := n.machine(t, "node-1")
	if _, err := create(c, "log/a", "first"); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, path := range []string{"log/a", "log/none", "", "../node-2/x", "checkpoint"} {
		_, err := c.Put(ctx, connect.NewRequest(&blobv1alpha1.PutRequest{Path: path, Data: []byte("x")}))
		wantRefusal(t, "Put "+path, err, connect.CodePermissionDenied, "rule")
		_, err = c.Get(ctx, connect.NewRequest(&blobv1alpha1.BlobGetRequest{Path: path}))
		wantRefusal(t, "Get "+path, err, connect.CodePermissionDenied, "rule")
		_, err = c.List(ctx, connect.NewRequest(&blobv1alpha1.BlobListRequest{Prefix: path}))
		wantRefusal(t, "List "+path, err, connect.CodePermissionDenied, "rule")
	}
	if got := n.read(t, "node-1/log/a"); got != "first" {
		t.Fatalf("the file holds %q", got)
	}
}

// A call that the port gets later, such as one that deletes, is refused by the listener and not only by a handler that knows it.
func TestACallThatNobodyKnowsIsRefusedByTheRule(t *testing.T) {
	n := start(t)
	hc := n.httpClient(t, n.td, sockettest.Leaf{URIs: []string{"spiffe://" + td + "/host/node-1"}})
	_, err := connect.NewClient[blobv1alpha1.BlobGetRequest, blobv1alpha1.BlobGetResponse](hc, "https://receiver/atoom.blob.v1alpha1.BlobService/Delete").
		CallUnary(context.Background(), connect.NewRequest(&blobv1alpha1.BlobGetRequest{Path: "log/a"}))
	wantRefusal(t, "a call of a later port", err, connect.CodePermissionDenied, "rule")
}

// Mounted by a host with no rule of its own, the handler refuses the same.
func TestTheHandlerItselfRefuses(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0o700); err != nil { //nolint:gosec // a directory, of its owner alone
		t.Fatal(err)
	}
	s, err := receiver.New(receiver.Options{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ctx := context.Background()
	_, err = s.Get(ctx, connect.NewRequest(&blobv1alpha1.BlobGetRequest{Path: "a"}))
	wantRefusal(t, "Get", err, connect.CodePermissionDenied, "rule")
	_, err = s.Put(ctx, connect.NewRequest(&blobv1alpha1.PutRequest{Path: "a"}))
	wantRefusal(t, "Put", err, connect.CodePermissionDenied, "rule")
	_, err = s.List(ctx, connect.NewRequest(&blobv1alpha1.BlobListRequest{}))
	wantRefusal(t, "List", err, connect.CodePermissionDenied, "rule")
	_, err = s.Create(ctx, connect.NewRequest(&blobv1alpha1.CreateRequest{Path: "a"}))
	wantRefusal(t, "Create with no caller", err, connect.CodePermissionDenied, socket.ReasonCaller)
}

func TestACertificateThatIsNotAMachinesIsRefused(t *testing.T) {
	n := start(t)
	other := sockettest.NewCA(t, "another CA")
	machine := "spiffe://" + td + "/host/node-1"
	rows := []struct {
		what string
		ca   *sockettest.CA
		leaf sockettest.Leaf
	}{
		{"expired", n.td, sockettest.Leaf{URIs: []string{machine}, NotBefore: time.Now().Add(-2 * time.Hour), NotAfter: time.Now().Add(-time.Hour)}},
		{"another CA", other, sockettest.Leaf{URIs: []string{machine}}},
		{"wrong trust domain", n.td, sockettest.Leaf{URIs: []string{"spiffe://other.example/host/node-1"}}},
		{"no URI", n.td, sockettest.Leaf{Names: []string{"node-1.example"}}},
		{"two URIs", n.td, sockettest.Leaf{URIs: []string{machine, "spiffe://" + td + "/host/node-2"}}},
		{"a Kubernetes id", n.td, sockettest.Leaf{URIs: []string{"spiffe://" + td + "/k8s/prod-1/ns/ns1/sa/writer"}}},
		{"a dot name", n.td, sockettest.Leaf{URIs: []string{"spiffe://" + td + "/host/.."}}},
		{"a longer path", n.td, sockettest.Leaf{URIs: []string{machine + "/x"}}},
	}
	for _, r := range rows {
		_, err := create(n.client(t, r.ca, r.leaf), "log/a", "x")
		wantRefusal(t, r.what, err, connect.CodeUnauthenticated, socket.ReasonToken)
	}
	// And no certificate at all.
	token := filepath.Join(t.TempDir(), "token")
	sockettest.WriteFile(t, token, []byte("not-a-certificate"))
	hc, err := socket.DialTLS(socket.DialConfig{Address: n.addr, CAFile: n.server.File(), TokenFile: token})
	if err != nil {
		t.Fatal(err)
	}
	_, err = create(blobv1alpha1connect.NewBlobServiceClient(hc, "https://receiver"), "log/a", "x")
	wantRefusal(t, "no certificate", err, connect.CodeUnauthenticated, socket.ReasonToken)
	entries, err := os.ReadDir(n.root)
	if err != nil || len(entries) != 0 {
		t.Fatalf("a refused caller wrote: %v %v", entries, err)
	}
}

func TestAPathThatCannotBeStored(t *testing.T) {
	n := start(t)
	c := n.machine(t, "node-1")
	if _, err := create(c, "log/a", "x"); err != nil {
		t.Fatal(err)
	}
	for what, path := range map[string]string{
		"empty": "", "a dot segment": "log/../x", "a leading dot": "log/.tmp-x", "a leading slash": "/x", "a NUL": "a\x00b",
		"32 segments, 33 with the folder": strings.Repeat("a/", 31) + "a",
		"too long with the folder":        strings.Repeat(strings.Repeat("a", 200)+"/", 5) + strings.Repeat("a", 18),
		"a file as a directory":           "log/a/b",
		"a directory as a file":           "log",
	} {
		_, err := create(c, path, "x")
		wantRefusal(t, what, err, connect.CodeInvalidArgument, "path")
	}
}

func TestAMessageOverTheLimitIsRefused(t *testing.T) {
	n := start(t)
	_, err := create(n.machine(t, "node-1"), "log/big", strings.Repeat("a", socket.DefaultReadMaxBytes))
	if connect.CodeOf(err) != connect.CodeResourceExhausted {
		t.Fatalf("%v", err)
	}
}

func TestAFullDiskIsUnavailableAndLeavesNothing(t *testing.T) {
	n := start(t)
	c := n.machine(t, "node-1")
	t.Cleanup(receiver.SetWriteError(&os.PathError{Op: "write", Path: "node-1/log/secret-name", Err: syscall.ENOSPC}))
	_, err := create(c, "log/secret-name", "x")
	wantRefusal(t, "a full disk", err, connect.CodeUnavailable, "engine")
	entries, rerr := os.ReadDir(filepath.Join(n.root, "node-1/log"))
	if rerr != nil || len(entries) != 0 {
		t.Fatalf("a failed write left %v %v", entries, rerr)
	}
	if log := n.logs.String(); !strings.Contains(log, "no space") || strings.Contains(log, "secret-name") {
		t.Fatalf("the log:\n%s", log)
	}
}

// A sender that lost its state sends a finished log again: it is told which files are there, and is not slowed until it fails.
func TestAFinishedLogSentAgain(t *testing.T) {
	const files = 2000
	n := start(t)
	c := n.machine(t, "node-1")
	for round, want := range []string{"", "taken"} {
		begin := time.Now()
		for i := range files {
			_, err := create(c, fmt.Sprintf("log/%06d", i), fmt.Sprintf("entry %d", i))
			if reason, _ := refusal.Reason(err); reason != want || (want == "") != (err == nil) {
				t.Fatalf("round %d, file %d: %v", round, i, err)
			}
		}
		t.Logf("round %d: %d files one after the other in %s", round, files, time.Since(begin).Round(time.Millisecond))
	}
}

// A directory made in a root with the setgid bit has the bit too, so that what is below keeps the group of the root.
func TestTheSetgidBitIsKept(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("a new directory takes the bit of its parent on Linux alone")
	}
	n := start(t)
	if err := os.Chmod(n.root, 0o750|os.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	if _, err := create(n.machine(t, "node-1"), "b/file", "x"); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]os.FileMode{
		"node-1": os.ModeDir | os.ModeSetgid | 0o750, "node-1/b": os.ModeDir | os.ModeSetgid | 0o750, "node-1/b/file": 0o640,
	} {
		fi, err := os.Stat(filepath.Join(n.root, name))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode() != want {
			t.Errorf("%s has mode %v, want %v", name, fi.Mode(), want)
		}
	}
}

func TestTheRootIsChecked(t *testing.T) {
	wide := t.TempDir()
	if err := os.Chmod(wide, 0o755); err != nil { //nolint:gosec // the mode that must be refused
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Fatal(err)
	}
	for what, root := range map[string]string{
		"none": "", "missing": filepath.Join(t.TempDir(), "none"), "open to others": wide, "a symlink": link,
	} {
		if _, err := receiver.New(receiver.Options{Root: root}); err == nil {
			t.Errorf("%s: taken", what)
		}
	}
}
