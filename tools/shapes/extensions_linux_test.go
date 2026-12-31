package shapes

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

const (
	// programsEnv is the directory with one directory for each program, <id>/atoom-<id>, as the zips hold them.
	programsEnv = "ATOOM_LAMBDA_PROGRAMS"
	// startEnv makes this test binary the starter of a program (starter).
	startEnv = "ATOOM_LAMBDA_START"

	allow   = "--allow-memory-read-by-same-user"
	missing = "MISSING dumpable"
)

// initLimit is how long Lambda gives an extension until it has registered.
const initLimit = 10 * time.Second

func TestMain(m *testing.M) {
	if program := os.Getenv(startEnv); program != "" {
		starter(program)
	}
	os.Exit(m.Run())
}

// starter puts the filter on this thread and becomes the program. The filter stays on the program and on every process that it starts.
func starter(program string) {
	runtime.LockOSThread()
	if err := refuse(); err != nil {
		fmt.Fprintln(os.Stderr, "the filter:", err)
		os.Exit(99)
	}
	env := slices.DeleteFunc(os.Environ(), func(v string) bool { return strings.HasPrefix(v, startEnv+"=") })
	name := "/opt/extensions/" + filepath.Base(program) // the name that Lambda starts it by
	if os.Getenv("_HANDLER") != "" {
		name = "/var/task/bootstrap"
	}
	err := syscall.Exec(program, []string{name}, env) //nolint:gosec // the program under test
	fmt.Fprintln(os.Stderr, "exec:", err)
	os.Exit(99)
}

// refuse makes the kernel answer as AWS Lambda's did on 2026-12-27 (Linux 5.10): EPERM to every prctl and to seccomp, and ENOSYS to
// Landlock. All else is allowed.
func refuse() error {
	const (
		prSetSeccomp, prSetNoNewPrivs, modeFilter = 22, 38, 2
		landlock                                  = 444              // landlock_create_ruleset, on every architecture
		load, jumpEqual, answer                   = 0x20, 0x15, 0x06 // BPF_LD|W|ABS, BPF_JMP|JEQ|K, BPF_RET|K
		allowed, errno                            = 0x7fff0000, 0x00050000
	)
	seccomp, known := map[string]uint32{"amd64": 317, "arm64": 277}[runtime.GOARCH]
	if !known {
		return errors.New("the number of seccomp is not known for " + runtime.GOARCH)
	}
	filter := []syscall.SockFilter{
		{Code: load, K: 0}, // the number of the call
		{Code: jumpEqual, K: syscall.SYS_PRCTL, Jt: 3},
		{Code: jumpEqual, K: seccomp, Jt: 2},
		{Code: jumpEqual, K: landlock, Jt: 2},
		{Code: answer, K: allowed},
		{Code: answer, K: errno | uint32(syscall.EPERM)},
		{Code: answer, K: errno | uint32(syscall.ENOSYS)},
	}
	program := syscall.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]} //nolint:gosec // seven
	if _, _, errno := syscall.RawSyscall6(syscall.SYS_PRCTL, prSetNoNewPrivs, 1, 0, 0, 0, 0); errno != 0 {
		return errno
	}
	if _, _, errno := syscall.RawSyscall(syscall.SYS_PRCTL, prSetSeccomp, modeFilter, uintptr(unsafe.Pointer(&program))); errno != 0 { //nolint:gosec // the call's argument
		return errno
	}
	return nil
}

// api is a stand-in of the Extensions API for one extension.
type api struct {
	registered chan string   // the name it registered with
	shutdown   chan struct{} // closed: the event that is waited for is SHUTDOWN
}

func (a *api) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.Method + " " + r.URL.Path {
	case "POST /2020-01-01/extension/register":
		if body, err := io.ReadAll(r.Body); err != nil || string(body) != `{"events":["SHUTDOWN"]}` {
			http.Error(w, "the events", http.StatusBadRequest)
			return
		}
		a.registered <- r.Header.Get("Lambda-Extension-Name")
		w.Header().Set("Lambda-Extension-Identifier", "1")
	case "GET /2020-01-01/extension/event/next":
		select {
		case <-a.shutdown:
			_, _ = io.WriteString(w, `{"eventType":"SHUTDOWN"}`)
		case <-r.Context().Done():
		}
	default:
		http.NotFound(w, r)
	}
}

// extension is one case: how a program is started, and what must come of it.
type extension struct {
	name string
	id   string
	args []string
	env  []string
	// refused is what the program says when it does not start; "" for one that does.
	refused string
	// open says that the program has to say that its memory is open.
	open bool
}

func (e extension) run(t *testing.T, programs string) {
	a := &api{registered: make(chan string, 1), shutdown: make(chan struct{})}
	server := httptest.NewServer(a)
	defer server.Close()
	name := "atoom-" + e.id
	args, err := json.Marshal(e.args)
	if err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	c := exec.CommandContext(ctx, self) //nolint:gosec // this binary
	c.Env = append([]string{
		startEnv + "=" + filepath.Join(programs, e.id, name),
		"AWS_LAMBDA_RUNTIME_API=" + strings.TrimPrefix(server.URL, "http://"),
		"AWS_LAMBDA_FUNCTION_NAME=example",
		"LAMBDA_TASK_ROOT=/var/task", // as in an image made from AWS's base image, which sets it for every process
		"ATOOM_" + strings.ToUpper(strings.ReplaceAll(e.id, "-", "_")) + "_ARGS=" + string(args),
		"TMPDIR=" + t.TempDir(),
	}, e.env...)
	var said bytes.Buffer
	c.Stdout, c.Stderr = &said, &said
	began := time.Now()
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- c.Wait() }()

	if e.refused != "" {
		select {
		case <-a.registered:
			t.Fatalf("it registered: %s", &said)
		case err := <-ended:
			if err == nil || !strings.Contains(said.String(), e.refused) {
				t.Fatalf("%v: %q, want a refusal that says %q", err, &said, e.refused)
			}
		}
		return
	}
	select {
	case err := <-ended:
		t.Fatalf("it ended before it registered: %v: %s", err, &said)
	case got := <-a.registered:
		if got != name {
			t.Errorf("it registered as %q", got)
		}
	}
	took := time.Since(began)
	if took > initLimit {
		t.Errorf("it registered after %s, and Lambda waits %s", took, initLimit)
	}
	memory := resident(t, c.Process.Pid)
	close(a.shutdown)
	if err := <-ended; err != nil {
		t.Errorf("the end: %v: %s", err, &said)
	}
	if e.open != strings.Contains(said.String(), missing) {
		t.Errorf("it says that its memory is open: %v, want %v: %s", !e.open, e.open, &said)
	}
	t.Logf("%s registered after %s, with %d MiB", name, took.Round(time.Millisecond), memory>>10)
}

// resident is the memory of a process in KiB.
func resident(t *testing.T, pid int) (kib int) {
	t.Helper()
	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		t.Error(err)
	}
	if _, after, ok := strings.Cut(string(status), "VmRSS:"); ok {
		_, _ = fmt.Sscan(after, &kib)
	}
	return kib
}

func write(t *testing.T, name, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// openBao answers the read of a Transit key as OpenBao does, a P-256 signing key, on a loopback address, and returns that address.
func openBao(t *testing.T) string {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	answer, err := json.Marshal(map[string]any{"data": map[string]any{
		"type": "ecdsa-p256", "exportable": false, "allow_plaintext_backup": false, "latest_version": 1,
		"keys": map[string]any{"1": map[string]any{"public_key": string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(answer) }))
	t.Cleanup(server.Close)
	return server.URL
}

// sealService answers the two calls of the seal contract that the start of a root that only encrypts makes, over HTTP/2 without TLS on
// a loopback address, and returns that address. The messages are written by hand: this module has no stubs of the contract.
func sealService(t *testing.T) string {
	t.Helper()
	// CapabilitiesResponse: one purpose, {name "keys", use USE_SEAL, code 1}. SealResponse: an envelope of 57 bytes, the
	// length of the envelope of the driver's check value.
	answers := map[string]string{
		"/atoom.seal.v1alpha1.SealService/Capabilities": "\x0a\x0a\x0a\x04keys\x10\x01\x18\x01",
		"/atoom.seal.v1alpha1.SealService/Seal":         "\x0a\x39" + strings.Repeat("e", 57),
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answer, ok := answers[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/proto")
		_, _ = io.WriteString(w, answer)
	}))
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	server.Config.Protocols = protocols
	server.Start()
	t.Cleanup(server.Close)
	return server.URL
}

// notStarted are the released extensions that this test does not start, each with why.
var notStarted = map[string]string{
	"transport-nats": "it connects to its broker before it serves; the conformance run of the transport port has one",
}

func TestEveryReleasedExtensionStartsAsLambdaStartsIt(t *testing.T) {
	programs := os.Getenv(programsEnv)
	if programs == "" {
		t.Skip("the programs are built by tools/scripts/conformance-lambda.sh")
	}
	if binary.NativeEndian.Uint16([]byte{1, 0}) != 1 {
		t.Skip("the filter reads its arguments on a little-endian machine only")
	}
	dir, err := os.MkdirTemp("", "l") // the path of a socket is short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := func(name string) string { return filepath.Join(dir, name) }
	model := func(id, name string, more ...string) []string {
		return append([]string{"--socket", socket(id + name), "--address", "http://127.0.0.1:1", "--model", "m", "--engine-version", "1",
			"--service", "local", "--reach", "machine"}, more...)
	}
	notify := func(member string) []string {
		return []string{"--config", write(t, "notify.json", `{"notify": {
			"templates": {"example": {"urgency": "urgent", "callers": ["uid:1000"], "fields": {"count": {"type": "number", "min": 1, "max": 9}}, "text": {"en": "Example\n{count}."}}},
			"destinations": {"ops": {"to": [`+map[bool]string{true: `"ops@example.com"`, false: `"-1000000000001"`}[strings.HasPrefix(member, `"mail"`)]+`], "callers": ["uid:1000"]}}}, `+member+`}`)}
	}
	password, bot := write(t, "password", "example\n"), write(t, "bot", "1:"+strings.Repeat("x", 35)+"\n")
	aws := func(name, drivers string, more ...string) []string {
		return append([]string{"--config", write(t, "aws.json", `{"drivers":[`+strings.ReplaceAll(drivers, "SOCKET", socket("aws"+name))+`]}`)}, more...)
	}
	login := []string{"AWS_REGION=eu-west-1", "AWS_ACCESS_KEY_ID=example", "AWS_SECRET_ACCESS_KEY=example", "AWS_EC2_METADATA_DISABLED=true"}
	decrypts := write(t, "purposes.json", `{"purposes":[{"name":"example","algorithm":"ROOT","operations":["decrypt"]}]}`)
	key := `{"name":"keys","driver":"key-awskms","socket":"SOCKET","settings":{"purposes":"` + decrypts + `"}}`
	table := `{"name":"items","driver":"store-dynamodb","socket":"SOCKET","settings":{"table":"example"}}`

	cases := []extension{
		{name: "aws", id: "aws", args: aws("t", table), env: login},
		// With the setting the memory lock decides, and that depends on the machine: common/harden has the tests of it.
		{name: "aws with a key that decrypts", id: "aws", args: aws("k", key), env: login, refused: allow},
		// Not released as a zip (record 0053), but the program keeps its extension mode: the script builds it all the same.
		{name: "store-memory", id: "store-memory", args: []string{"--socket", socket("m")}},
		{name: "source-file", id: "source-file", args: []string{"--socket", socket("f"), "--dir", t.TempDir()}},
		{name: "notify-mail", id: "notify-mail", args: append(notify(`"mail": {"host": "127.0.0.1", "tls": "starttls", "from": "a@example.com", "username": "a@example.com", "passwordFile": "`+password+`"}`), "--socket", socket("nm"))},
		{name: "notify-telegram", id: "notify-telegram", args: append(notify(`"telegram": {"tokenFile": "`+bot+`", "url": "http://127.0.0.1:1"}`), "--socket", socket("nt"))},
	}
	// key-openbao checks its keys before it serves, so a stand-in of OpenBao answers the read of one. A key that only signs needs no
	// setting; a root does.
	bao := openBao(t)
	token := write(t, "token", "example\n")
	openbao := func(id, algorithm, operations string, more ...string) []string {
		declared := write(t, "purposes.json", `{"purposes":[{"name":"example","algorithm":"`+algorithm+`","operations":["`+operations+`"]}]}`)
		return append([]string{"--socket", socket("b" + id), "--address", bao, "--token-file", token, "--purposes", declared}, more...)
	}
	cases = append(cases,
		extension{name: "key-openbao", id: "key-openbao", args: openbao("s", "ES256", "sign")},
		extension{name: "key-openbao with a root", id: "key-openbao", args: openbao("r", "ROOT", "decrypt"), refused: allow})
	// Every purpose of key-service is a root, so it starts with the setting alone.
	sealer := sealService(t)
	keyService := func(id string, more ...string) []string {
		declared := write(t, "purposes.json", `{"purposes":[{"name":"example","algorithm":"ROOT","operations":["encrypt"]}]}`)
		return append([]string{"--socket", socket("ks" + id), "--address", sealer, "--seal-purpose", "keys", "--purposes", declared}, more...)
	}
	cases = append(cases,
		extension{name: "key-service", id: "key-service", args: keyService("r"), refused: allow},
		extension{name: "key-service with the setting", id: "key-service", args: keyService("a", allow), open: true})
	for _, id := range []string{"convert-scan-openai", "describe-openai", "embed-openai", "rerank-openai", "transcribe-openai"} {
		cases = append(cases,
			extension{name: id, id: id, args: model(id, "r"), refused: allow},
			extension{name: id + " with the setting", id: id, args: model(id, "a", allow), open: true})
	}
	cases = append(cases,
		extension{name: "convert-pdf", id: "convert-pdf", args: []string{"--socket", socket("pr")}, refused: allow},
		extension{name: "convert-pdf with one setting", id: "convert-pdf", args: []string{"--socket", socket("po"), allow}, refused: "--allow-unconfined"},
		extension{name: "convert-pdf with both settings", id: "convert-pdf", args: []string{"--socket", socket("pa"), allow, "--allow-unconfined"}, open: true},
		extension{name: "convert-office", id: "convert-office", args: []string{"--socket", socket("or")}, refused: allow},
		extension{name: "convert-office with one setting", id: "convert-office", args: []string{"--socket", socket("oo"), allow}, refused: "--allow-unconfined"},
		extension{name: "convert-office with both settings", id: "convert-office", args: []string{"--socket", socket("oa"), allow, "--allow-unconfined"}, open: true})

	released, err := os.ReadFile("../release/drivers.tsv")
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.Lines(string(released)) {
		f := strings.Split(line, "\t")
		if strings.HasPrefix(line, "#") || len(f) < 7 || f[6] != "extension" {
			continue
		}
		if notStarted[f[0]] == "" && !slices.ContainsFunc(cases, func(e extension) bool { return e.id == f[0] && e.refused == "" }) {
			t.Errorf("the extension %s has no case here", f[0])
		}
	}
	for _, e := range cases {
		t.Run(e.name, func(t *testing.T) {
			t.Parallel()
			e.run(t, programs)
		})
	}
}
