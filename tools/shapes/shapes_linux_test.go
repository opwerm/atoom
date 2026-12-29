package shapes

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const (
	// partsEnv is the directory of the programs that the shapes are made of: example, store-rqlite, rqlited, atoom-aws and kmsserver.
	partsEnv = "ATOOM_SHAPES_PARTS"
	// The images: example (made from the same executable), PostgreSQL and DynamoDB Local.
	exampleImageEnv  = "ATOOM_SHAPES_EXAMPLE_IMAGE"
	postgresImageEnv = "ATOOM_SHAPES_POSTGRES_IMAGE"
	dynamodbImageEnv = "ATOOM_SHAPES_DYNAMODB_IMAGE"

	patience = 40 * time.Second
	ceiling  = 3 // of a counter, in the example
)

func need(t *testing.T, name string) string {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		t.Skipf("%s is not set: tools/scripts/conformance-shapes.sh sets it", name)
	}
	return v
}

// eventually waits until f has no error.
func eventually(t *testing.T, what string, f func() error) {
	t.Helper()
	var err error
	for end := time.Now().Add(patience); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if err = f(); err == nil {
			return
		}
	}
	t.Fatalf("%s: %v", what, err)
}

// output is what a program said, readable while it runs.
type output struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.text.Write(p)
}

func (o *output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.text.String()
}

// program is a process that a test started. The test stops it at its end, if nothing did before.
type program struct {
	name  string
	cmd   *exec.Cmd
	said  output
	ended chan struct{}
	err   error
}

func start(t *testing.T, env []string, path string, args ...string) *program {
	t.Helper()
	p := &program{name: filepath.Base(path), cmd: exec.Command(path, args...), ended: make(chan struct{})} //nolint:gosec // a program that the script built
	p.cmd.Env = append(os.Environ(), env...)
	p.cmd.Stdout, p.cmd.Stderr = &p.said, &p.said
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { p.err = p.cmd.Wait(); close(p.ended) }()
	t.Cleanup(func() {
		p.end(syscall.SIGKILL)
		if t.Failed() {
			t.Logf("%s said:\n%s", p.name, &p.said)
		}
	})
	return p
}

// end sends the signal and waits for the end.
func (p *program) end(s syscall.Signal) {
	_ = p.cmd.Process.Signal(s)
	select {
	case <-p.ended:
	case <-time.After(10 * time.Second):
		_ = p.cmd.Process.Kill()
		<-p.ended
	}
}

// ready waits until f has no error, and fails at once when the program ends before.
func (p *program) ready(t *testing.T, f func() error) {
	t.Helper()
	eventually(t, p.name+" is not ready", func() error {
		select {
		case <-p.ended:
			t.Fatalf("%s ended: %v", p.name, p.err)
		default:
		}
		return f()
	})
}

func there(path string) func() error {
	return func() error { _, err := os.Stat(path); return err }
}

func answers(url string) func() error {
	client := &http.Client{Timeout: 3 * time.Second}
	return func() error {
		res, err := client.Get(url) //nolint:noctx // the client has a limit
		if err != nil {
			return err
		}
		_ = res.Body.Close()
		if res.StatusCode >= http.StatusInternalServerError {
			return fmt.Errorf("%s: %s", url, res.Status)
		}
		return nil
	}
}

// given are the addresses that address gave out: the system may give a port again before the program it was meant for listens.
var given sync.Map

// address is a loopback address where nothing listens now, and that no other test of this run was given.
func address(t *testing.T) string {
	t.Helper()
	for {
		l, err := net.Listen("tcp", "127.0.0.1:0") //nolint:noctx // closed at once
		if err != nil {
			t.Fatal(err)
		}
		a := l.Addr().String()
		_ = l.Close()
		if _, again := given.LoadOrStore(a, true); !again {
			return a
		}
	}
}

// short is a directory with a short path: the path of a socket holds about 108 bytes.
func short(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "s")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// door is one instance of the example, however it is reached.
type door func(method, path, body string) (status int, answer string, err error)

func overHTTP(base string) door {
	client := &http.Client{Timeout: 30 * time.Second}
	return func(method, path, body string) (int, string, error) {
		req, err := http.NewRequest(method, base+path, strings.NewReader(body)) //nolint:noctx // the client has a limit
		if err != nil {
			return 0, "", err
		}
		res, err := client.Do(req)
		if err != nil {
			return 0, "", err
		}
		defer func() { _ = res.Body.Close() }()
		answer, err := io.ReadAll(res.Body)
		return res.StatusCode, string(answer), err
	}
}

// wants makes one call and holds it to the status and, when it is not empty, the answer.
func (d door) wants(t *testing.T, method, path, body string, status int, answer string) string {
	t.Helper()
	got, text, err := d(method, path, body)
	if err != nil || got != status || answer != "" && text != answer {
		t.Fatalf("%s %s: %d %q %v, want %d %q", method, path, got, text, err, status, answer)
	}
	return text
}

// work is what an installation does, at every instance of it at the same time. It returns a token that the installation signed.
func work(t *testing.T, doors ...door) (token string) {
	t.Helper()
	// The first notes, each at its own instance: they agree on one data key.
	together(t, len(doors), func(i int) error {
		status, text, err := doors[i](http.MethodPut, fmt.Sprintf("/notes/first-%d", i), "one")
		if err != nil || status != http.StatusOK {
			return fmt.Errorf("the first note: %d %q %w", status, text, err)
		}
		return nil
	})
	first, last := doors[0], doors[len(doors)-1]
	for i := range doors {
		last.wants(t, http.MethodGet, fmt.Sprintf("/notes/first-%d", i), "", http.StatusOK, "one")
	}
	last.wants(t, http.MethodPut, "/notes/first-0", "two", http.StatusConflict, "")
	first.wants(t, http.MethodGet, "/notes/none", "", http.StatusNotFound, "")

	const claims = `{"sub":"example"}`
	token = first.wants(t, http.MethodPost, "/tokens", claims, http.StatusOK, "")
	last.wants(t, http.MethodPost, "/verify", token, http.StatusOK, claims)
	header, _, _ := strings.Cut(token, ".")
	last.wants(t, http.MethodPost, "/verify", header+".e30."+token[strings.LastIndex(token, ".")+1:], http.StatusBadRequest, "")

	// Five calls for each instance at once, and a counter that lets three through.
	var mu sync.Mutex
	counted := map[int]int{}
	together(t, 5*len(doors), func(i int) error {
		status, _, err := doors[i%len(doors)](http.MethodPost, "/count/once", "")
		mu.Lock()
		counted[status]++
		mu.Unlock()
		return err
	})
	if counted[http.StatusOK] != ceiling || counted[http.StatusTooManyRequests] != 5*len(doors)-ceiling {
		t.Fatalf("the counter let through %v, want %d", counted, ceiling)
	}
	return token
}

// still is what holds after a part of the installation was lost: all that was acknowledged is there, and the work goes on.
func still(t *testing.T, token, note string, doors ...door) {
	t.Helper()
	for i, d := range doors {
		eventually(t, "a note from before", func() error {
			status, text, err := d(http.MethodGet, "/notes/first-0", "")
			if err != nil || status != http.StatusOK || text != "one" {
				return fmt.Errorf("%d %q %w", status, text, err)
			}
			return nil
		})
		d.wants(t, http.MethodPost, "/verify", token, http.StatusOK, "")
		d.wants(t, http.MethodPost, "/count/once", "", http.StatusTooManyRequests, "")
		d.wants(t, http.MethodPut, fmt.Sprintf("/notes/%s-%d", note, i), "three", http.StatusOK, "")
	}
}

func together(t *testing.T, n int, f func(i int) error) {
	t.Helper()
	errs := make(chan error, n)
	for i := range n {
		go func() { errs <- f(i) }()
	}
	for range n {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
	if t.Failed() {
		t.FailNow()
	}
}

type object = map[string]any

// configure writes a configuration of the example.
func configure(t *testing.T, store string, settings object, keys object, more object) string {
	t.Helper()
	c := object{"store": object{"driver": store, "settings": settings}, "keys": keys}
	for k, v := range more {
		c[k] = v
	}
	text, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	return write(t, "example.json", string(text))
}

func softwareKeys(dir string) object {
	return object{"driver": "key-software", "settings": object{"stateDir": dir}}
}

// example starts the program with an address of its own.
func example(t *testing.T, listen, config string) (*program, door) {
	t.Helper()
	p := start(t, nil, filepath.Join(need(t, partsEnv), "example"), "serve", "--config", config)
	p.ready(t, answers("http://"+listen+"/"))
	return p, overHTTP("http://" + listen)
}

func (p *program) memory(t *testing.T) string {
	t.Helper()
	return fmt.Sprintf("%s %d MiB", p.name, resident(t, p.cmd.Process.Pid)>>10)
}

// keyDirectory is an empty state directory of the software key driver.
func keyDirectory(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "keys")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

// sharedKeys makes the keys of an installation once, with the example itself, and gives n instances a copy each.
func sharedKeys(t *testing.T, n int) (dirs []string) {
	t.Helper()
	made, listen := keyDirectory(t), address(t)
	p, d := example(t, listen, configure(t, "store-memory", nil, softwareKeys(made), object{"listen": listen, "allowLossyStore": true}))
	work(t, d)
	p.end(syscall.SIGTERM)
	for range n {
		dir := keyDirectory(t)
		if err := os.CopyFS(dir, os.DirFS(made)); err != nil {
			t.Fatal(err)
		}
		files, _ := filepath.Glob(filepath.Join(dir, "*"))
		for _, f := range files {
			if err := os.Chmod(f, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		dirs = append(dirs, dir)
	}
	return dirs
}

// One program and nothing else: the store is in its memory, so a new start has the keys and no note.
func TestOneProgramAlone(t *testing.T) {
	need(t, partsEnv)
	t.Parallel()
	listen := address(t)
	config := configure(t, "store-memory", nil, softwareKeys(keyDirectory(t)), object{"listen": listen, "allowLossyStore": true})
	p, d := example(t, listen, config)
	token := work(t, d)
	t.Logf("one program: %s", p.memory(t))
	unused, err := net.Dial("tcp", listen) //nolint:noctx // a client may open a connection and never use it: the end is still a good one
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unused.Close() }()
	p.end(syscall.SIGTERM)
	if p.err != nil {
		t.Errorf("the end: %v", p.err)
	}
	_, d = example(t, listen, config)
	d.wants(t, http.MethodPost, "/verify", token, http.StatusOK, "")
	d.wants(t, http.MethodGet, "/notes/first-0", "", http.StatusNotFound, "")

	// Without the setting that accepts it, a store that forgets is refused.
	refused := start(t, nil, filepath.Join(need(t, partsEnv), "example"), "serve", "--config",
		configure(t, "store-memory", nil, softwareKeys(keyDirectory(t)), object{"listen": listen}))
	<-refused.ended
	if refused.err == nil || !strings.Contains(refused.said.String(), "strict") {
		t.Errorf("a store that forgets: %v: %s", refused.err, &refused.said)
	}
}

// board is one machine with its own three programs: rqlite, the driver in front of it, and the example.
type board struct {
	t        *testing.T
	id       string
	dir      string
	http     string // rqlite's
	raft     string
	listen   string
	config   string
	cluster  []string // more arguments of rqlited
	programs []*program
	door     door
}

func newBoard(t *testing.T, id, keys string) *board {
	b := &board{t: t, id: id, dir: short(t), http: address(t), raft: address(t), listen: address(t)}
	b.config = configure(t, "socket:"+b.socket(), nil, softwareKeys(keys), object{"listen": b.listen})
	return b
}

func (b *board) socket() string { return filepath.Join(b.dir, "store") }

// node starts rqlite; up starts the rest, once rqlite has a leader.
func (b *board) node() {
	args := append([]string{"-node-id", b.id, "-http-addr", b.http, "-raft-addr", b.raft}, b.cluster...)
	b.programs = []*program{start(b.t, nil, filepath.Join(need(b.t, partsEnv), "rqlited"), append(args, filepath.Join(b.dir, "data"))...)}
}

func (b *board) up() {
	b.t.Helper()
	b.programs[0].ready(b.t, answers("http://"+b.http+"/readyz"))
	_ = os.Remove(b.socket())
	store := start(b.t, nil, filepath.Join(need(b.t, partsEnv), "store-rqlite"), "serve", "--socket", b.socket(), "--rqlite-url", "http://"+b.http, "--namespace", "durable")
	store.ready(b.t, there(b.socket()))
	p, d := example(b.t, b.listen, b.config)
	b.programs, b.door = append(b.programs, store, p), d
}

// powerCut kills all that the board runs.
func (b *board) powerCut() {
	for _, p := range b.programs {
		p.end(syscall.SIGKILL)
	}
}

func (b *board) memory() string {
	var parts []string
	for _, p := range b.programs {
		parts = append(parts, p.memory(b.t))
	}
	return strings.Join(parts, ", ")
}

func TestOneMachine(t *testing.T) {
	need(t, partsEnv)
	t.Parallel()
	b := newBoard(t, "1", keyDirectory(t))
	b.node()
	b.up()
	token := work(t, b.door)
	t.Logf("one machine: %s", b.memory())
	b.powerCut()
	b.node()
	b.up()
	still(t, token, "after", b.door)
}

func TestThreeBoards(t *testing.T) {
	need(t, partsEnv)
	t.Parallel()
	var boards []*board
	var join []string
	for i, keys := range sharedKeys(t, 3) {
		b := newBoard(t, fmt.Sprint(i+1), keys)
		boards, join = append(boards, b), append(join, b.raft)
	}
	for _, b := range boards {
		b.cluster = []string{"-bootstrap-expect", "3", "-join", strings.Join(join, ",")}
		b.node()
	}
	var doors []door
	for _, b := range boards {
		b.up()
		doors = append(doors, b.door)
	}
	token := work(t, doors...)
	t.Logf("each of three boards: %s", boards[0].memory())
	// Each board in turn is lost and comes back, so one of the three was the leader.
	for i, lost := range boards {
		lost.powerCut()
		name := "without-" + lost.id
		still(t, token, name, doors[(i+1)%3], doors[(i+2)%3])
		lost.node()
		lost.up()
		lost.door.wants(t, http.MethodGet, "/notes/"+name+"-0", "", http.StatusOK, "three")
	}
}

func docker(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).Output() //nolint:gosec,noctx // the test's own arguments
	if err != nil {
		said := ""
		if e, ok := err.(*exec.ExitError); ok { //nolint:errorlint // Output returns it bare
			said = string(e.Stderr)
		}
		t.Fatalf("docker %s: %v: %s", args[0], err, said)
	}
	return strings.TrimSpace(string(out))
}

// container starts a container and removes it, with its volumes, at the end of the test.
func container(t *testing.T, args ...string) (id string) {
	t.Helper()
	id = docker(t, append([]string{"run", "--detach"}, args...)...)
	t.Cleanup(func() {
		if t.Failed() {
			out, _ := exec.Command("docker", "logs", "--tail", "30", id).CombinedOutput() //nolint:gosec,noctx // the container of this test
			t.Logf("container %s said:\n%s", id[:12], out)
		}
		_ = exec.Command("docker", "rm", "--force", "--volumes", id).Run() //nolint:gosec,noctx // the same
	})
	return id
}

// published is the loopback address of a container's port. It changes when the container starts again.
func published(t *testing.T, id, port string) string {
	t.Helper()
	first, _, _ := strings.Cut(docker(t, "port", id, port), "\n")
	return first
}

// Two containers under the rules of a restricted pod, on PostgreSQL in a third.
func TestContainers(t *testing.T) {
	image, postgres := need(t, exampleImageEnv), need(t, postgresImageEnv)
	t.Parallel()
	network := fmt.Sprintf("atoom-shapes-%d", os.Getpid())
	// From the range that is reserved for tests (RFC 2544): docker's own choice may be a range that the machine routes elsewhere, a VPN's say.
	docker(t, "network", "create", "--subnet", fmt.Sprintf("198.18.%d.0/28", os.Getpid()%256), network)
	t.Cleanup(func() { _ = exec.Command("docker", "network", "rm", network).Run() }) //nolint:gosec,noctx // the network of this test
	database := container(t, "--network", network, "--network-alias", "postgres", "--env", "POSTGRES_PASSWORD=local", postgres)
	eventually(t, "PostgreSQL", func() error {
		return exec.Command("docker", "exec", database, "pg_isready", "--host", "127.0.0.1", "--username", "postgres").Run() //nolint:gosec,noctx // the same
	})

	config := configure(t, "store-postgres", object{"dsn": "postgres://postgres:local@postgres:5432/postgres?sslmode=disable"}, softwareKeys("/keys"), //nolint:gosec // a throw-away server
		object{"listen": ":8080"})
	var pods []string
	doors := make([]door, 2)
	enter := func(i int) {
		at := "http://" + published(t, pods[i], "8080/tcp")
		eventually(t, "the container", answers(at+"/"))
		doors[i] = overHTTP(at)
	}
	for i, keys := range sharedKeys(t, 2) {
		pods = append(pods, container(t, "--network", network, "--publish", "127.0.0.1::8080",
			"--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()), "--read-only", "--cap-drop", "ALL", "--security-opt", "no-new-privileges",
			"--memory", "64m", "--memory-swap", "64m",
			"--volume", keys+":/keys:ro", "--volume", config+":/example.json:ro", image, "serve", "--config", "/example.json"))
		enter(i)
	}
	token := work(t, doors...)
	var pid int
	_, _ = fmt.Sscan(docker(t, "inspect", "--format", "{{.State.Pid}}", pods[0]), &pid)
	t.Logf("each of two containers: example %d MiB, of 64", resident(t, pid)>>10)
	for i, id := range pods {
		docker(t, "kill", id)
		still(t, token, fmt.Sprintf("without-%d", i), doors[1-i])
		docker(t, "start", id)
		enter(i)
	}
	docker(t, "kill", database)
	docker(t, "start", database)
	still(t, token, "after", doors...)
}

// function is a stand-in of the Runtime API for one execution environment: one event at a time.
type function struct {
	events chan event
	mu     sync.Mutex
	now    event
}

type event struct {
	text   []byte
	answer chan []byte
}

func (f *function) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.Method + " " + r.URL.Path {
	case "GET /2018-06-01/runtime/invocation/next":
		select {
		case e := <-f.events:
			f.mu.Lock()
			f.now = e
			f.mu.Unlock()
			w.Header().Set("Lambda-Runtime-Aws-Request-Id", "1")
			_, _ = w.Write(e.text)
		case <-r.Context().Done():
		}
	case "POST /2018-06-01/runtime/invocation/1/response":
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.now.answer <- body
		f.mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	default:
		http.NotFound(w, r)
	}
}

// invoke is a call as Lambda's HTTP API hands it to the function.
func (f *function) invoke(method, path, body string) (int, string, error) {
	text, err := json.Marshal(object{"version": "2.0", "rawPath": path, "body": body, "requestContext": object{"http": object{"method": method}}})
	if err != nil {
		return 0, "", err
	}
	e, limit := event{text, make(chan []byte, 1)}, time.After(patience)
	select {
	case f.events <- e:
	case <-limit:
		return 0, "", fmt.Errorf("the function took no event in %s", patience)
	}
	select {
	case answer := <-e.answer:
		var out struct {
			Status int    `json:"statusCode"`
			Body   string `json:"body"`
		}
		err := json.Unmarshal(answer, &out)
		return out.Status, out.Body, err
	case <-limit:
		return 0, "", fmt.Errorf("the function did not answer in %s", patience)
	}
}

// An AWS Lambda function on DynamoDB and KMS, all three stand-ins, in two execution environments.
func TestLambdaFunction(t *testing.T) {
	parts, image := need(t, partsEnv), need(t, dynamodbImageEnv)
	t.Parallel()
	database := container(t, "--publish", "127.0.0.1::8000", image, "-jar", "DynamoDBLocal.jar", "-inMemory", "-port", "8000")
	dynamodb := "http://" + published(t, database, "8000/tcp")
	urlFile := filepath.Join(t.TempDir(), "url")
	kms := start(t, nil, filepath.Join(parts, "kmsserver"), "--url-file", urlFile)
	var url []byte
	kms.ready(t, func() (err error) {
		if url, err = os.ReadFile(urlFile); err == nil && !bytes.HasSuffix(url, []byte("\n")) { //nolint:gosec // a file of this test
			err = io.ErrUnexpectedEOF
		}
		return err
	})
	aws := []string{"AWS_REGION=us-east-1", "AWS_ACCESS_KEY_ID=example", "AWS_SECRET_ACCESS_KEY=example", "AWS_EC2_METADATA_DISABLED=true",
		"AWS_ENDPOINT_URL_DYNAMODB=" + dynamodb, "AWS_ENDPOINT_URL_KMS=" + strings.TrimSpace(string(url))}
	table := write(t, "table.json", `{"drivers":[{"name":"items","driver":"store-dynamodb","socket":"`+filepath.Join(short(t), "s")+
		`","endpoint":"`+dynamodb+`","settings":{"table":"example"}}]}`)
	eventually(t, "the table", func() error {
		p := start(t, aws, filepath.Join(parts, "atoom-aws"), "create-table", "--config", table, "--instance", "items")
		<-p.ended
		return p.err
	})

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	environment := func(allowed bool) (*program, *function) {
		config := configure(t, "store-dynamodb", object{"table": "example"}, object{"driver": "key-awskms", "settings": object{"createKeys": true}},
			object{"allowMemoryReadBySameUser": allowed})
		f := &function{events: make(chan event)}
		server := httptest.NewServer(f)
		p := start(t, append([]string{startEnv + "=" + filepath.Join(parts, "example"), "_HANDLER=none",
			"AWS_LAMBDA_RUNTIME_API=" + strings.TrimPrefix(server.URL, "http://"), `EXAMPLE_ARGS=["serve","--config","` + config + `"]`}, aws...), self)
		t.Cleanup(func() { p.end(syscall.SIGKILL); server.Close() }) // the server waits for the call that the program holds
		return p, f
	}
	refused, _ := environment(false)
	<-refused.ended
	if refused.err == nil || !strings.Contains(refused.said.String(), "dumpable") {
		t.Errorf("without the setting: %v: %s", refused.err, &refused.said)
	}

	began := time.Now()
	p, one := environment(true)
	_, two := environment(true)
	token := work(t, one.invoke, two.invoke)
	t.Logf("each of two functions: example %d MiB; the first work was done %s after the start", resident(t, p.cmd.Process.Pid)>>10, time.Since(began).Round(time.Millisecond))
	if !strings.Contains(p.said.String(), missing) {
		t.Errorf("it does not say that its memory is open: %s", &p.said)
	}
	p.end(syscall.SIGKILL)
	_, three := environment(true)
	still(t, token, "after", two.invoke, three.invoke)
}
