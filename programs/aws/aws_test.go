package atoomaws

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"

	"atoom.id/common/harden"
	"atoom.id/socket"
	"atoom.id/socket/sockettest"
	sourcev1alpha1 "atoom.id/source/gen/atoom/source/v1alpha1"
	"atoom.id/source/gen/atoom/source/v1alpha1/sourcev1alpha1connect"
)

// TestMain keeps the SDK away from the files and the metadata service of the machine, and the test binary from hardening itself.
func TestMain(m *testing.M) {
	for k, v := range map[string]string{
		"AWS_ACCESS_KEY_ID": "placeholder", "AWS_SECRET_ACCESS_KEY": "placeholder", "AWS_SESSION_TOKEN": "", "AWS_PROFILE": "",
		"AWS_REGION": "eu-west-1", "AWS_EC2_METADATA_DISABLED": "true", "AWS_CONFIG_FILE": os.DevNull,
		"AWS_SHARED_CREDENTIALS_FILE": os.DevNull, "AWS_MAX_ATTEMPTS": "1",
	} {
		_ = os.Setenv(k, v)
	}
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); strings.HasPrefix(name, "AWS_ENDPOINT_URL") || name == "AWS_IGNORE_CONFIGURED_ENDPOINT_URLS" {
			_ = os.Unsetenv(name)
		}
	}
	hardenProcess = func(harden.Options) (harden.Report, error) {
		return harden.Report{Steps: []string{"stand-in of the tests"}, MemoryPath: harden.MemoryMlocked}, nil
	}
	onSwapLoss = func(func(error)) {}
	os.Exit(m.Run())
}

func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "aws")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func write(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(shortDir(t), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func purposes(t *testing.T, algorithm, operation string) string {
	t.Helper()
	return write(t, "purposes.json", fmt.Sprintf(`{"purposes":[{"name":"proof","algorithm":%q,"operations":[%q]}]}`, algorithm, operation))
}

// invoke runs the program to its end.
func invoke(args ...string) (code int, stdout, stderr string) {
	var out, errb bytes.Buffer
	code = Run(args, "v-test", &out, &errb, func() {})
	return code, out.String(), errb.String()
}

// running starts serve in the background and returns once every listener is bound; stop ends it and returns the status.
func running(t *testing.T, path string) (stop func() (int, string)) {
	t.Helper()
	c, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var errb bytes.Buffer
	ready := make(chan struct{})
	done := make(chan int, 1)
	go func() { done <- serve(ctx, cancel, c, harden.Options{}, &errb, func() { close(ready) }) }()
	select {
	case <-ready:
	case code := <-done:
		cancel()
		t.Fatalf("serve ended with %d: %s", code, errb.String())
	case <-time.After(10 * time.Second):
		t.Fatal("not ready")
	}
	var once sync.Once
	var code int
	stop = func() (int, string) {
		once.Do(func() {
			cancel()
			code = <-done
		})
		return code, errb.String()
	}
	t.Cleanup(func() { stop() })
	return stop
}

// parameterStore is a stand-in for Parameter Store that holds one value under every name but "absent", and records who asked.
type parameterStore struct {
	value string
	mu    sync.Mutex
	auth  []string
}

func (p *parameterStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var in struct{ Name string }
	_ = json.NewDecoder(r.Body).Decode(&in)
	p.mu.Lock()
	p.auth = append(p.auth, r.Header.Get("Authorization"))
	p.mu.Unlock()
	w.Header().Set("Content-Type", "application/x-amz-json-1.1")
	if in.Name == "absent" {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"__type":"ParameterNotFound"}`)
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"Parameter": map[string]any{"Name": in.Name, "Type": "String", "Value": p.value, "Version": 1}})
}

func store(t *testing.T, value string) (*parameterStore, string) {
	t.Helper()
	p := &parameterStore{value: value}
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	return p, srv.URL
}

func read(t *testing.T, hc *http.Client, base string) (string, error) {
	t.Helper()
	client := sourcev1alpha1connect.NewSourceServiceClient(hc, base)
	res, err := client.Read(context.Background(), connect.NewRequest(&sourcev1alpha1.ReadRequest{Name: "boundary"}))
	if err != nil {
		return "", err
	}
	return string(res.Msg.GetData()), nil
}

func TestEveryRefusalOfTheConfiguration(t *testing.T) {
	signing := purposes(t, "ES256", "sign")
	one := func(members string) string {
		return `{"drivers":[{"name":"a","driver":"source-ssm","socket":"/s/a"` + members + `}]}`
	}
	of := func(members string) string { return `{"drivers":[{` + members + `}]}` }
	listener := func(members string) string {
		return of(`"name":"a","driver":"source-ssm","listen":{"address":":8443","tlsCert":"/c","tlsKey":"/k","tokenIssuer":"https://i.example","tokenAudience":"x","allow":["sa:n/a"]` + members + `}`)
	}
	for _, good := range []string{one(""), one(`,"settings":{}`), listener(""),
		one(`,"endpoint":"https://vpce.example"`), one(`,"endpoint":"http://127.0.0.2:4566"`), one(`,"endpoint":"http://[::1]:4566"`), one(`,"endpoint":"http://LocalHost:4566"`),
		of(`"name":"` + strings.Repeat("n", 54) + `","driver":"source-ssm","socket":"/s/a","assumeRole":"arn:aws:iam::111111111111:role/r","externalId":"a-b:c/d"`),
		of(`"name":"` + strings.Repeat("n", 63) + `","driver":"source-ssm","socket":"/s/a"`),
		`{"drivers":[{"name":"a","driver":"source-ssm","listen":{"address":":8443","tlsCert":"/c","tlsKey":"/k","tokenIssuer":"https://i.example","tokenAudience":"x","allow":["sa:n/a"]}},
			{"name":"b","driver":"source-ssm","listen":{"address":":8444","tlsCert":"/c","tlsKey":"/k","tokenIssuer":"https://i.example","tokenAudience":"y","allow":["sa:n/a"]}}]}`,
	} {
		if _, err := parseConfig([]byte(good)); err != nil {
			t.Fatalf("%s: %v", good, err)
		}
	}
	for name, tc := range map[string]struct{ file, want string }{
		"not JSON":                  {`{`, "not one JSON object"},
		"an array":                  {`[]`, "not one JSON object"},
		"something after it":        {one("") + `{}`, "not one JSON object"},
		"a member twice":            {one(`,"region":"a","region":"b"`), "twice"},
		"an unknown member":         {`{"drivers":[],"default":{}}`, `unknown member "default"`},
		"another spelling":          {one(`,"Region":"a"`), `unknown member "drivers[0].Region"`},
		"an unknown setting":        {one(`,"settings":{"Path":"/a"}`), `unknown member "settings.Path"`},
		"a null":                    {one(`,"region":null`), "is null"},
		"a null setting":            {one(`,"settings":{"path":null}`), "is null"},
		"the wrong type":            {one(`,"region":5`), "wrong type"},
		"the wrong type of setting": {one(`,"settings":{"path":5}`), "wrong type"},
		"settings not an object":    {one(`,"settings":[]`), "settings is an object"},
		"no drivers":                {`{}`, "drivers is empty"},
		"no name":                   {of(`"driver":"source-ssm","socket":"/s/a"`), "name is"},
		"a bad name":                {of(`"name":"A b","driver":"source-ssm","socket":"/s/a"`), "name is"},
		"a name twice":              {`{"drivers":[{"name":"a","driver":"source-ssm","socket":"/s/a"},{"name":"a","driver":"source-ssm","socket":"/s/b"}]}`, "two instances"},
		"a socket twice":            {`{"drivers":[{"name":"a","driver":"source-ssm","socket":"/s/a"},{"name":"b","driver":"source-ssm","socket":"/s/./a"}]}`, "each instance has its own"},
		"an unknown driver":         {of(`"name":"a","driver":"ssm","socket":"/s/a"`), "unknown driver"},
		"no socket and no listen":   {of(`"name":"a","driver":"source-ssm"`), "exactly one of"},
		"both":                      {one(`,"listen":{"address":":8443"}`), "exactly one of"},
		"a relative socket":         {of(`"name":"a","driver":"source-ssm","socket":"a.sock"`), "absolute"},
		"an empty allowUids":        {one(`,"allowUids":[]`), "allowUids is empty"},
		"both allowances":           {one(`,"allowUids":[1],"allowAnyUid":true`), "exclude each other"},
		"a group 0":                 {one(`,"socketGid":0`), "socket-gid"},
		"a bad mode":                {one(`,"socketMode":"999"`), "octal"},
		"a bad endpoint":            {one(`,"endpoint":"ftp://x"`), "endpoint"},
		"a user in the endpoint":    {one(`,"endpoint":"https://u@x"`), "endpoint"},
		"a bad role":                {one(`,"assumeRole":"admin"`), "assumeRole"},
		"a name too long to assume": {of(`"name":"` + strings.Repeat("n", 55) + `","driver":"source-ssm","socket":"/s/a","assumeRole":"arn:aws:iam::111111111111:role/r"`), "at most 54"},
		"externalId without a role": {one(`,"externalId":"abc"`), "externalId is for assumeRole"},
		"a bad externalId":          {one(`,"assumeRole":"arn:aws:iam::111111111111:role/r","externalId":"a b"`), "externalId is 2 to"},
		"stsEndpoint in clear":      {one(`,"stsEndpoint":"http://sts.example"`), "stsEndpoint is http only"},
		"an empty endpoint":         {one(`,"endpoint":""`), "endpoint"},
		"http to another machine":   {one(`,"endpoint":"http://ssm.example"`), "loopback"},
		"http to a private address": {one(`,"endpoint":"http://10.0.0.1:4566"`), "loopback"},
		"http to a look-alike":      {one(`,"endpoint":"http://localhost.example"`), "loopback"},
		"one audience twice": {`{"drivers":[{"name":"a","driver":"source-ssm","listen":{"address":":8443","tlsCert":"/c","tlsKey":"/k","tokenIssuer":"https://i.example","tokenAudience":"x","allow":["sa:n/a"]}},
			{"name":"b","driver":"source-ssm","listen":{"address":":8444","tlsCert":"/c","tlsKey":"/k","tokenIssuer":"https://i.example/","tokenAudience":"x","allow":["sa:n/b"]}}]}`, "audience of its own"},
		"a driver's own refusal":   {one(`,"settings":{"path":"a"}`), "Options.Path"},
		"a bad emitter name":       {of(`"name":"a","driver":"transport-sqs","socket":"/s/a","settings":{"queueUrl":"https://sqs.example/1/q.fifo","emitter":"a\u0000b"}`), "setting emitter cannot be carried unchanged"},
		"a required setting":       {of(`"name":"a","driver":"blob-s3","socket":"/s/a"`), "Bucket"},
		"no purposes":              {of(`"name":"a","driver":"key-awskms","socket":"/s/a"`), "purposes"},
		"purposes not there":       {of(`"name":"a","driver":"key-awskms","socket":"/s/a","settings":{"purposes":"/none"}`), "cannot be read"},
		"a guard on a listener":    {of(`"name":"a","driver":"source-ssm","allowUids":[1],"listen":{"address":":8443"}`), "is for a socket"},
		"an unknown listen member": {listener(`,"x":1`), `unknown member "drivers[0].listen.x"`},
		"no port":                  {of(`"name":"a","driver":"source-ssm","listen":{"address":"host"}`), "host:port"},
		"port 0":                   {of(`"name":"a","driver":"source-ssm","listen":{"address":":0"}`), "port number"},
		"no allow":                 {of(`"name":"a","driver":"source-ssm","listen":{"address":":8443"}`), "allow is required"},
		"a pattern in allow":       {of(`"name":"a","driver":"source-ssm","listen":{"address":":8443","allow":["sa:n/*"]}`), "not sa:"},
		"no certificate":           {of(`"name":"a","driver":"source-ssm","listen":{"address":":8443","allow":["sa:n/a"]}`), "tls-cert"},
		"two authenticators":       {listener(`,"spiffeCluster":"c"`), "exclude each other"},
		"a bad lifetime":           {listener(`,"tokenMaxLifetime":"x"`), "token-max-lifetime"},
		"no places":                {listener(`,"maxUnaccepted":0`), "maxUnaccepted is a positive number"},
		"fewer than no places":     {listener(`,"maxUnaccepted":-1`), "maxUnaccepted is a positive number"},
		"places as a string":       {listener(`,"maxUnaccepted":"64"`), "wrong type"},
		"no time to be accepted":   {listener(`,"acceptTimeout":"0s"`), "acceptTimeout is a positive duration"},
		"a time with no unit":      {listener(`,"acceptTimeout":"10"`), "acceptTimeout is a positive duration"},
		"an empty time":            {listener(`,"acceptTimeout":""`), "acceptTimeout is a positive duration"},
		"keys beside others":       {`{"drivers":[{"name":"k","driver":"key-awskms","socket":"/s/k","settings":{"purposes":"` + signing + `"}},{"name":"a","driver":"source-ssm","socket":"/s/a"}]}`, "keysWithOtherDrivers"},
	} {
		_, err := parseConfig([]byte(tc.file))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v; want %q", name, err, tc.want)
		}
	}
}

func TestTheLimitsOfAListenerReachItsConfiguration(t *testing.T) {
	for members, want := range map[string]socket.TLSConfig{
		"": {},
		`,"maxUnaccepted":512,"acceptTimeout":"3s"`: {MaxUnaccepted: 512, AcceptTimeout: 3 * time.Second},
	} {
		c, err := parseConfig([]byte(`{"drivers":[{"name":"a","driver":"source-ssm","listen":{"address":":8443","tlsCert":"/c","tlsKey":"/k",` +
			`"tokenIssuer":"https://i.example","tokenAudience":"x","allow":["sa:n/a"]` + members + `}}]}`))
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		got, err := c.Drivers[0].tlsConfig(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if got.MaxUnaccepted != want.MaxUnaccepted || got.AcceptTimeout != want.AcceptTimeout {
			t.Errorf("%q: %d places for %v; want %d for %v", members, got.MaxUnaccepted, got.AcceptTimeout, want.MaxUnaccepted, want.AcceptTimeout)
		}
	}
}

func TestTheKeyRule(t *testing.T) {
	signing := purposes(t, "ES256", "sign")
	key := func(name string) string {
		return `{"name":"` + name + `","driver":"key-awskms","socket":"/s/` + name + `","settings":{"purposes":"` + signing + `"}}`
	}
	other := `{"name":"a","driver":"source-ssm","socket":"/s/a"}`
	for name, tc := range map[string]struct {
		file string
		ok   bool
	}{
		"two key instances":            {`{"drivers":[` + key("k") + `,` + key("l") + `]}`, true},
		"a key beside another":         {`{"drivers":[` + key("k") + `,` + other + `]}`, false},
		"said to be meant":             {`{"keysWithOtherDrivers":true,"drivers":[` + key("k") + `,` + other + `]}`, true},
		"said to be meant, not needed": {`{"keysWithOtherDrivers":true,"drivers":[` + other + `]}`, true},
		"said false":                   {`{"keysWithOtherDrivers":false,"drivers":[` + other + `,` + key("k") + `]}`, false},
	} {
		if _, err := parseConfig([]byte(tc.file)); (err == nil) != tc.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestCommandsAndStatuses(t *testing.T) {
	good := write(t, "anything", `{"drivers":[{"name":"a","driver":"source-ssm","socket":"/s/a"}]}`)
	if code, out, _ := invoke("version"); code != 0 || out != "v-test\n" {
		t.Errorf("version: %d %q", code, out)
	}
	if code, out, errb := invoke("check", "--config", good); code != 0 || !strings.Contains(out, "1 instance") {
		t.Errorf("check: %d %q %q", code, out, errb)
	}
	for _, args := range [][]string{
		nil, {"nope"}, {"check"}, {"check", "--config", "/none"}, {"check", "--config", good, "more"}, {"serve", "--config", write(t, "bad", `{}`)},
		{"probe", "--config", good}, {"probe", "--config", good, "--instance", "b"}, {"probe", "--config", good, "--instance", "a"},
		{"create-table", "--config", good, "--instance", "a"}, {"check", "--config", good, "--instance", "a"},
	} {
		if code, _, errb := invoke(args...); code != 2 || errb == "" {
			t.Errorf("%q: %d %q", args, code, errb)
		}
	}
}

// check calls nothing: neither AWS nor the issuer of a listener's tokens.
func TestCheckOpensNoConnection(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	defer srv.Close()
	iss := sockettest.NewIssuer(t)
	path := write(t, "c", fmt.Sprintf(`{"drivers":[{"name":"a","driver":"source-ssm","endpoint":%q,
		"listen":{"address":":8443","tlsCert":"/c","tlsKey":"/k","tokenIssuer":%q,"tokenAudience":"x","tokenJwksCa":%q,"allow":["sa:n/a"]}},
		{"name":"b","driver":"store-dynamodb","socket":"/s/b","endpoint":%q,"settings":{"createTable":true}}]}`, srv.URL, iss.URL, iss.CAFile, srv.URL))
	if code, _, errb := invoke("check", "--config", path); code != 0 {
		t.Fatalf("%d %q", code, errb)
	}
	time.Sleep(100 * time.Millisecond)
	if requests.Load() != 0 || iss.Fetches() != 0 {
		t.Fatalf("requests %d, fetches of the key set %d", requests.Load(), iss.Fetches())
	}
}

func TestTwoInstancesOfOneDriver(t *testing.T) {
	_, first := store(t, "first")
	_, second := store(t, "second")
	dir := shortDir(t)
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	path := write(t, "c", fmt.Sprintf(`{"drivers":[{"name":"a","driver":"source-ssm","socket":%q,"endpoint":%q},
		{"name":"b","driver":"source-ssm","socket":%q,"endpoint":%q}]}`, a, first, b, second))
	if code, _, _ := invoke("ready", "--config", path); code != 1 {
		t.Errorf("ready before serve: %d", code)
	}
	stop := running(t, path)
	if code, _, errb := invoke("ready", "--config", path); code != 0 {
		t.Errorf("ready: %d %q", code, errb)
	}
	for socketPath, want := range map[string]string{a: "first", b: "second"} {
		if got, err := read(t, socket.Client(socketPath), "http://source"); err != nil || got != want {
			t.Errorf("%s: %q %v", want, got, err)
		}
	}
	if code, errb := stop(); code != 0 {
		t.Fatalf("serve ended with %d: %s", code, errb)
	}
	for _, p := range []string{a, b} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("%s is still there", p)
		}
	}
}

// A listener that cannot be bound ends the program before anything serves, and the sockets already bound are removed.
func TestAListenerThatCannotBeBound(t *testing.T) {
	a := filepath.Join(shortDir(t), "a")
	path := write(t, "c", fmt.Sprintf(`{"drivers":[{"name":"a","driver":"source-ssm","socket":%q},
		{"name":"b","driver":"source-ssm","socket":"/does/not/exist/b"}]}`, a))
	served := false
	old := serveBound
	t.Cleanup(func() { serveBound = old })
	serveBound = func(context.Context, *socket.Bound, string, http.Handler) error { served = true; return nil }
	code, _, errb := invoke("serve", "--config", path)
	if code != 1 || served || !strings.Contains(errb, "b:") {
		t.Fatalf("%d served %v %q", code, served, errb)
	}
	if _, err := os.Lstat(a); !os.IsNotExist(err) {
		t.Errorf("the first socket is still there: %v", err)
	}
}

func TestAListenerThatFailsStopsTheProgram(t *testing.T) {
	dir := shortDir(t)
	path := write(t, "c", fmt.Sprintf(`{"drivers":[{"name":"a","driver":"source-ssm","socket":%q},
		{"name":"b","driver":"source-ssm","socket":%q}]}`, filepath.Join(dir, "a"), filepath.Join(dir, "b")))
	old := serveBound
	t.Cleanup(func() { serveBound = old })
	serveBound = func(ctx context.Context, b *socket.Bound, p string, h http.Handler) error {
		if strings.HasSuffix(b.Addr().String(), "/b") || strings.Contains(b.Addr().String(), "/b.tmp-") {
			return errors.New("broken")
		}
		return old(ctx, b, p, h)
	}
	code, _, errb := invoke("serve", "--config", path)
	if code != 1 || !strings.Contains(errb, "b: the listener stopped: broken") {
		t.Fatalf("%d %q", code, errb)
	}
}

func TestAKeyThatBringsMaterialHardensBeforeAnyClient(t *testing.T) {
	var events []string
	oldHarden, oldLoad, oldHook := hardenProcess, loadAWS, onSwapLoss
	t.Cleanup(func() { hardenProcess, loadAWS, onSwapLoss = oldHarden, oldLoad, oldHook })
	refuse := true
	onSwapLoss = func(func(error)) { events = append(events, "hook") }
	var accepts harden.Options
	hardenProcess = func(o harden.Options) (harden.Report, error) {
		accepts = o
		events = append(events, "harden")
		if refuse {
			return harden.Report{}, &harden.StepError{Step: harden.StepMemoryLock, Err: errors.New("cannot allocate memory")}
		}
		return harden.Report{MemoryPath: harden.MemoryMlocked}, nil
	}
	loadAWS = func(context.Context, ...func(*config.LoadOptions) error) (aws.Config, error) {
		events = append(events, "aws")
		return aws.Config{}, errors.New("no AWS in this test")
	}
	path := write(t, "c", `{"drivers":[{"name":"k","driver":"key-awskms","socket":"/s/k","settings":{"purposes":"`+purposes(t, "ROOT", "decrypt")+`"}}]}`)
	code, _, errb := invoke("serve", "--config", path)
	if code != 1 || !slices.Equal(events, []string{"hook", "harden"}) || !strings.Contains(errb, "memory-lock") {
		t.Fatalf("refused: %d %v %q", code, events, errb)
	}
	events, refuse = nil, false
	code, _, errb = invoke("serve", "--config", path)
	if code != 1 || !slices.Equal(events, []string{"hook", "harden", "aws"}) || !strings.Contains(errb, "process hardened") {
		t.Fatalf("applied: %d %v %q", code, events, errb)
	}
	if accepts.AllowMemoryReadBySameUser {
		t.Fatal("the setting is on by default")
	}
	if _, _, _ = invoke("serve", "--config", path, "--allow-memory-read-by-same-user"); !accepts.AllowMemoryReadBySameUser {
		t.Fatal("the setting did not reach the hardening")
	}
	events = nil
	signing := write(t, "d", `{"drivers":[{"name":"k","driver":"key-awskms","socket":"/s/k","settings":{"purposes":"`+purposes(t, "ES256", "sign")+`"}}]}`)
	if _, _, _ = invoke("serve", "--config", signing); !slices.Equal(events, []string{"aws"}) {
		t.Fatalf("a signing key: %v", events)
	}
}

func freeAddress(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().String()
}

func TestTheNetworkListenerAdmitsTheListedWorkloadOnly(t *testing.T) {
	_, endpoint := store(t, "over the network")
	iss := sockettest.NewIssuer(t)
	ca := sockettest.NewCA(t, "ca")
	cert, key := ca.ServerFiles(t, "127.0.0.1")
	address := freeAddress(t)
	path := write(t, "c", fmt.Sprintf(`{"drivers":[{"name":"a","driver":"source-ssm","endpoint":%q,"listen":{"address":%q,"tlsCert":%q,"tlsKey":%q,
		"tokenIssuer":%q,"tokenAudience":"atoom","tokenJwksCa":%q,"allow":["sa:ns/app"]}}]}`, endpoint, address, cert, key, iss.URL, iss.CAFile))
	running(t, path)
	if code, _, errb := invoke("ready", "--config", path); code != 0 {
		t.Errorf("ready: %d %q", code, errb)
	}
	as := func(name string) (string, error) {
		token := write(t, "token", iss.Mint(t, sockettest.Token{Claims: iss.Claims("atoom", "ns", name, time.Now())}))
		hc, err := socket.DialTLS(socket.DialConfig{Address: address, CAFile: ca.File(), TokenFile: token})
		if err != nil {
			t.Fatal(err)
		}
		return read(t, hc, "https://source")
	}
	// The key set is fetched in the background: the first calls may find none.
	got, err := as("app")
	for deadline := time.Now().Add(5 * time.Second); connect.CodeOf(err) == connect.CodeUnavailable && time.Now().Before(deadline); got, err = as("app") {
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil || got != "over the network" {
		t.Fatalf("the listed workload: %q %v", got, err)
	}
	if _, err := as("other"); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("another workload: %v", err)
	}
}

// fakeSTS is a stand-in for STS that answers AssumeRole and AssumeRoleWithWebIdentity with credentials of its own.
func fakeSTS(t *testing.T, roles *[]string, mu *sync.Mutex) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		mu.Lock()
		asked := r.PostForm.Get("RoleArn") + " " + r.PostForm.Get("RoleSessionName")
		if id := r.PostForm.Get("ExternalId"); id != "" {
			asked += " " + id
		}
		*roles = append(*roles, asked)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/xml")
		// Not the request's own word: the two answers that this fake knows.
		action := "AssumeRole"
		if r.PostForm.Get("Action") == "AssumeRoleWithWebIdentity" {
			action = "AssumeRoleWithWebIdentity"
		}
		_, _ = fmt.Fprintf(w, `<%[1]sResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><%[1]sResult><Credentials>
<AccessKeyId>ASSUMEDKEY</AccessKeyId><SecretAccessKey>s</SecretAccessKey><SessionToken>t</SessionToken><Expiration>%[2]s</Expiration>
</Credentials></%[1]sResult></%[1]sResponse>`, action, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// An instance with assumeRole calls its service with the role's credentials; one without calls with the process's own.
func TestAssumeRole(t *testing.T) {
	var roles []string
	var mu sync.Mutex
	stsURL := fakeSTS(t, &roles, &mu)
	own, ownURL := store(t, "own")
	assumed, assumedURL := store(t, "assumed")
	dir := shortDir(t)
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	path := write(t, "c", fmt.Sprintf(`{"drivers":[{"name":"a","driver":"source-ssm","socket":%q,"endpoint":%q},
		{"name":"b","driver":"source-ssm","socket":%q,"endpoint":%q,"assumeRole":"arn:aws:iam::111111111111:role/example","externalId":"shared-word","stsEndpoint":%q}]}`, a, ownURL, b, assumedURL, stsURL))
	running(t, path)
	for _, s := range []string{a, b} {
		if _, err := read(t, socket.Client(s), "http://source"); err != nil {
			t.Fatal(err)
		}
	}
	if len(own.auth) != 1 || !strings.Contains(own.auth[0], "Credential=placeholder/") {
		t.Errorf("without a role: %q", own.auth)
	}
	if len(assumed.auth) != 1 || !strings.Contains(assumed.auth[0], "Credential=ASSUMEDKEY/") {
		t.Errorf("with a role: %q", assumed.auth)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(roles, []string{"arn:aws:iam::111111111111:role/example atoom-aws-b shared-word"}) {
		t.Errorf("STS was asked %q", roles)
	}
}

func TestProbe(t *testing.T) {
	_, endpoint := store(t, "a value nobody sees")
	path := write(t, "c", fmt.Sprintf(`{"drivers":[{"name":"a","driver":"source-ssm","socket":"/s/a","endpoint":%q}]}`, endpoint))
	code, out, errb := invoke("probe", "--config", path, "--instance", "a", "--name", "boundary")
	if code != 0 || !strings.Contains(out, "parameter ok: 19 bytes") || strings.Contains(out+errb, "nobody sees") {
		t.Errorf("%d %q %q", code, out, errb)
	}
	if code, _, errb := invoke("probe", "--config", path, "--instance", "a", "--name", "absent"); code != 3 || !strings.Contains(errb, "no such parameter") {
		t.Errorf("absent: %d %q", code, errb)
	}
}
