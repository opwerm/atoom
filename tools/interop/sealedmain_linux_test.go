package interop

// The commands of the thin main of key/software over sealed keys (record 0092), as programs, against the key service of
// sealedkeys_test.go: seal-key, serve --settings, seal-root-version, and the move from readable key files. Linux only, as the main is.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/common/refusal"
	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
	"atoom.id/key/gen/atoom/key/v1alpha1/keyv1alpha1connect"
	"atoom.id/key/keyid"
	"atoom.id/key/purpose"
)

type ran struct {
	code           int
	stdout, stderr string
}

func command(t *testing.T, bin string, args ...string) ran {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...) //nolint:gosec // the binary this test built
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	if cmd.ProcessState == nil {
		t.Fatal(err)
	}
	return ran{cmd.ProcessState.ExitCode(), out.String(), errb.String()}
}

// served is `software serve` running. stop ends it as a service manager does, and returns its exit status and what it wrote.
func served(t *testing.T, bin string, args ...string) (keyv1alpha1connect.KeyStoreServiceClient, func() (int, string)) {
	t.Helper()
	dir, err := os.MkdirTemp("", "s")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "s")
	cmd := exec.Command(bin, append([]string{"serve", "--socket", path}, args...)...) //nolint:gosec // the binary this test built
	log := &logged{}
	cmd.Stderr = log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = cmd.Wait()
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill() // by the handle of the process this test started
		<-done
	})
	for range 1000 {
		if exists(path) {
			break
		}
		select {
		case <-done:
			t.Fatalf("serve ended: %s", log)
		case <-time.After(10 * time.Millisecond):
		}
	}
	hc := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", path)
	}}}
	client := keyv1alpha1connect.NewKeyStoreServiceClient(hc, "http://key")
	return client, func() (int, string) {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Fatalf("serve did not end: %s", log)
		}
		return cmd.ProcessState.ExitCode(), log.String()
	}
}

// open waits until the driver behind the client has its keys, and returns the public key of the signing purpose.
func openedKey(t *testing.T, client keyv1alpha1connect.KeyStoreServiceClient) []byte {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		res, err := client.PublicKey(t.Context(), connect.NewRequest(&keyv1alpha1.PublicKeyRequest{Purpose: "signing"}))
		if err == nil {
			return res.Msg.GetSpkiDer()
		}
		if connect.CodeOf(err) != connect.CodeUnavailable || time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// printed takes the key_id, the root version and the public half from what seal-key printed.
func printed(t *testing.T, out string) (id string, version uint32, spki []byte) {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(line, "key_id: "); ok {
			id = v
		}
		if v, ok := strings.CutPrefix(line, "root version: "); ok {
			n, err := strconv.ParseUint(v, 10, 32)
			if err != nil {
				t.Fatal(err)
			}
			version = uint32(n)
		}
	}
	if b, _ := pem.Decode([]byte(out[max(strings.Index(out, "-----BEGIN"), 0):])); b != nil {
		spki = b.Bytes
		if b.Type != "PUBLIC KEY" {
			t.Fatalf("printed a %s", b.Type)
		}
		if _, err := x509.ParsePKIXPublicKey(spki); err != nil {
			t.Fatal(err)
		}
	}
	if id == "" {
		t.Fatalf("no key_id in %q", out)
	}
	return id, version, spki
}

func TestTheMainOverSealedKeys(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "software")
	build := exec.Command("go", "build", "-o", bin, "atoom.id/key/software/cmd/software") //nolint:gosec // the test's own directory
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	s := newKeyService(t)
	stop := s.listen(t, 0)
	theUsualRights(s)
	// The service takes tokens once it has the issuer's keys.
	newSealedKey(t, s, "signing", purpose.ES256)

	decls := []purpose.Declaration{rootDecl, signingDecl}
	raw, err := purpose.Marshal(purpose.MustNew(decls))
	if err != nil {
		t.Fatal(err)
	}
	purposes := filepath.Join(t.TempDir(), "purposes.json")
	if err := os.WriteFile(purposes, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	// The move of section 8: the program serves from readable files.
	state := filepath.Join(t.TempDir(), "state")
	if r := command(t, bin, "root-version", "--state-dir", state, "--purposes", purposes, "--purpose", "root"); r.code != 0 {
		t.Fatal(r.stderr)
	}
	fromFiles := func() []byte {
		client, end := served(t, bin, "--state-dir", state, "--purposes", purposes, "--lab-root")
		defer end()
		res, err := client.Ensure(t.Context(), connect.NewRequest(&keyv1alpha1.EnsureRequest{Purpose: "signing", Algorithm: purpose.ES256}))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg.GetSpkiDer()
	}
	oldPublic := fromFiles()

	// 1 and 2: new keys beside the old files, which stay in use, and their public halves to register.
	keeper, server := newProgram(t, s, "keeper"), newProgram(t, s, "server")
	var signingPublic []byte
	for _, key := range []struct{ name, algorithm string }{{"root", "ROOT"}, {"signing", "ES256"}} {
		out := filepath.Join(server.dir, key.name+".sealed.json")
		r := command(t, bin, "seal-key", "--settings", keeper.path(), "--purpose", key.name, "--algorithm", key.algorithm, "--out", out)
		if r.code != 0 {
			t.Fatal(r.stderr)
		}
		id, version, spki := printed(t, r.stdout)
		file, err := os.ReadFile(out) //nolint:gosec // the test's file
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case key.name == "root" && (version != 1 || spki != nil):
			t.Fatalf("root: %s", r.stdout)
		case key.name == "signing":
			if sum := sha256.Sum256(spki); id != keyid.Software(spki) {
				t.Fatalf("key_id %s is not of the public half (%x)", id, sum)
			}
			signingPublic = spki
		}
		for _, text := range []string{r.stdout, r.stderr, string(file)} {
			if strings.Contains(text, "PRIVATE") || strings.Contains(text, "root key set") {
				t.Fatalf("the secret is in the output: %s", text)
			}
		}
		server.keys[key.name]["file"], server.keys[key.name]["keyId"] = key.name+".sealed.json", id
		if version != 0 {
			server.keys[key.name]["rootVersion"] = version
		}
		keeper.keys[key.name] = server.keys[key.name]
		keeper.pin(key.name, sealedKey{file: file, keyID: id, version: version})
		server.write()

		// --out - prints the sealed value and nothing else there.
		r = command(t, bin, "seal-key", "--settings", keeper.path(), "--purpose", key.name, "--algorithm", key.algorithm, "--out", "-")
		var v map[string]any
		if r.code != 0 || json.Unmarshal([]byte(r.stdout), &v) != nil || v["envelope"] == nil || !strings.Contains(r.stderr, "key_id: ") {
			t.Fatalf("--out -: %d %q %q", r.code, r.stdout, r.stderr)
		}
	}
	if bytes.Equal(signingPublic, oldPublic) {
		t.Fatal("the new key is the old one")
	}

	// 3: the settings in place of the state directory, started while the service is away.
	stop()
	client, end := served(t, bin, "--settings", server.path(), "--purposes", purposes)
	_, err = client.Capabilities(t.Context(), connect.NewRequest(&keyv1alpha1.CapabilitiesRequest{}))
	if reason, _ := refusal.Reason(err); connect.CodeOf(err) != connect.CodeUnavailable || reason != "keys" {
		t.Errorf("while the service is away: %v", err)
	}
	s.listen(t, 0)
	if got := openedKey(t, client); !bytes.Equal(got, signingPublic) {
		t.Error("the driver serves another key than the printed one")
	}
	digest := sha256.Sum256([]byte("m"))
	if _, err := client.Sign(t.Context(), connect.NewRequest(&keyv1alpha1.SignRequest{Purpose: "signing", Digest: digest[:], Algorithm: "ES256"})); err != nil {
		t.Error(err)
	}
	code, log := end()
	token, err := os.ReadFile(filepath.Join(server.dir, "token"))
	if err != nil {
		t.Fatal(err)
	}
	if code != 0 || !strings.Contains(log, "process hardened") || !strings.Contains(log, "the keys are open") {
		t.Errorf("exit %d: %s", code, log)
	}
	if strings.Contains(log, string(token)) || strings.Contains(log, server.dir) {
		t.Errorf("the log holds the token or a path: %s", log)
	}

	// The way back: the old files serve the old key.
	if !bytes.Equal(fromFiles(), oldPublic) {
		t.Error("the way back gives another key")
	}

	// A new root version, by the keeper.
	next := filepath.Join(server.dir, "root.2.sealed.json")
	r := command(t, bin, "seal-root-version", "--settings", keeper.path(), "--purpose", "root", "--out", next)
	if r.code != 0 {
		t.Fatal(r.stderr)
	}
	id, version, _ := printed(t, r.stdout)
	if version != 2 || id != server.keys["root"]["keyId"] {
		t.Fatalf("%s", r.stdout)
	}
	server.keys["root"]["file"], server.keys["root"]["rootVersion"] = "root.2.sealed.json", version
	server.write()
	client, end = served(t, bin, "--settings", server.path(), "--purposes", purposes)
	openedKey(t, client)
	if code, log := end(); code != 0 {
		t.Errorf("exit %d: %s", code, log)
	}

	// A refusal ends serve with status 1 and names the keys.
	s.grant("server", "open", "signing", false)
	r = command(t, bin, "serve", "--socket", filepath.Join(t.TempDir(), "s"), "--settings", server.path(), "--purposes", purposes)
	if r.code != 1 || !strings.Contains(r.stderr, "permission_denied, rule") || !strings.Contains(r.stderr, "asked for: root, signing") {
		t.Errorf("a refusal: %d %s", r.code, r.stderr)
	}
}
