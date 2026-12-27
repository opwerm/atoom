package unseal

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/mlkem"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"filippo.io/age"

	"atoom.id/common/harden"
	keyv1alpha1 "atoom.id/key/gen/atoom/key/v1alpha1"
	"atoom.id/key/pair"
	"atoom.id/key/yubikey"
	"atoom.id/key/yubikey/yubikeytest"
	"atoom.id/sealedfile"
)

var ctx = context.Background()

const passphrase = "a passphrase of a test, not a secret"

// person answers what the program asks.
type person struct {
	secret string
	asked  []string
	said   []string
}

func (p *person) Secret(q string) (string, error) { p.asked = append(p.asked, q); return p.secret, nil }
func (p *person) Say(t string)                    { p.said = append(p.said, t) }

type ran struct {
	code     int
	out, err string
}

func (r ran) want(t *testing.T, code int, parts ...string) {
	t.Helper()
	if r.code != code {
		t.Errorf("exit %d, not %d\n%s%s", r.code, code, r.out, r.err)
	}
	for _, p := range parts {
		if !strings.Contains(r.out+r.err, p) {
			t.Errorf("without %q:\n%s%s", p, r.out, r.err)
		}
	}
}

func run(e Env, args ...string) ran {
	var out, errs bytes.Buffer
	e.Stdout, e.Stderr = &out, &errs
	if e.UI == nil {
		e.UI = &person{secret: passphrase}
	}
	if e.Harden == nil {
		e.Harden = func() error { return nil }
	}
	return ran{Run(ctx, args, e), out.String(), errs.String()}
}

// software makes a pair and its pair file.
type own struct {
	seed, private []byte
	pair          *pair.Private
}

func newOwn(t *testing.T) own {
	t.Helper()
	pq, err := mlkem.GenerateKey1024()
	if err != nil {
		t.Fatal(err)
	}
	ec, err := ecdh.P384().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	h, err := software(pq.Bytes(), ec.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	return own{pq.Bytes(), ec.Bytes(), h.private}
}

func (o own) content() string {
	p := o.pair.Public()
	return string(pairFile{Version: 1, Seed: o.seed, Private: o.private, MLKEM1024: p.MLKEM1024(), P384: p.P384()}.canonical())
}

func closed(t *testing.T, content string, factor int) []byte {
	t.Helper()
	r, err := age.NewScryptRecipient(passphrase)
	if err != nil {
		t.Fatal(err)
	}
	r.SetWorkFactor(factor)
	return encrypted(t, content, r)
}

func encrypted(t *testing.T, content string, r ...age.Recipient) []byte {
	t.Helper()
	var b bytes.Buffer
	w, err := age.Encrypt(&b, r...)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(w, content); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func put(t *testing.T, dir, name string, b []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func seal(t *testing.T, id, content string, r ...sealedfile.Recipient) []byte {
	t.Helper()
	var b bytes.Buffer
	w, err := sealedfile.Create(ctx, &b, sealedfile.Options{ID: id, Fields: map[string]string{"name": "../../" + id}, Recovery: r})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(w, content); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestADirectoryIsOpenedAndSaysWhatDoesNotOpen(t *testing.T) {
	o, other := newOwn(t), newOwn(t)
	dir := t.TempDir()
	key := put(t, dir, "key", closed(t, o.content(), 10))
	in := filepath.Join(dir, "in")
	big := strings.Repeat("0123456789", 20_000)
	put(t, in, "a.age", seal(t, "one", big, sealedfile.ToPair(o.pair.Public())))
	put(t, in, "deep/b.age", seal(t, "two", "", sealedfile.ToPair(o.pair.Public())))
	put(t, in, "notes.txt", []byte("no sealed file"))
	if err := os.Symlink("/etc/hostname", filepath.Join(in, "link")); err != nil {
		t.Fatal(err)
	}
	r := run(Env{}, "open", "--pair", key, in)
	r.want(t, 0, `ok       "a.age" id "one", 200000 octets, {"name":"../../one"}`, `ok       "deep/b.age" id "two", 0 octets`, `skipped  "notes.txt"`, `skipped  "link"`, "2 opened, 0 FAILED, 2 skipped")

	out := filepath.Join(dir, "out")
	run(Env{}, "open", "--pair", key, "--to", out, in).want(t, 0)
	if b, err := os.ReadFile(filepath.Join(out, "a")); err != nil || string(b) != big { //nolint:gosec // the file of this test
		t.Errorf("%d octets, %v", len(b), err)
	}
	run(Env{}, "open", "--pair", key, "--to", out, in).want(t, 1, "already", "0 opened, 2 FAILED")

	cut := seal(t, "cut", big, sealedfile.ToPair(o.pair.Public()))
	put(t, in, "cut.age", cut[:len(cut)-1000])
	put(t, in, "strange.age", seal(t, "strange", "x", sealedfile.ToPair(other.pair.Public())))
	put(t, in, "plain.age", encrypted(t, "x", hybrid(t).Recipient()))
	out = filepath.Join(dir, "out2")
	run(Env{}, "open", "--pair", key, "--to", out, in).want(t, 1, `FAILED   "cut.age"`, `FAILED   "strange.age"`, "no key", `FAILED   "plain.age"`, "2 opened, 3 FAILED, 2 skipped")
	left, err := filepath.Glob(filepath.Join(out, "*"))
	if err != nil || len(left) != 2 {
		t.Errorf("in the target: %v, %v", left, err)
	}
	if hidden, _ := filepath.Glob(filepath.Join(out, ".unseal*")); len(hidden) != 0 {
		t.Errorf("left behind: %v", hidden)
	}
	run(Env{}, "open", "--pair", key, t.TempDir()).want(t, 1, "0 opened, 0 FAILED, 0 skipped")
	run(Env{}, "open", "--pair", key, filepath.Join(dir, "nothing")).want(t, 1, "NOT FINISHED")
}

func hybrid(t *testing.T) *age.HybridIdentity {
	t.Helper()
	k, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestThePairFileIsReadStrictly(t *testing.T) {
	o, other := newOwn(t), newOwn(t)
	good := o.content()
	b64 := base64.StdEncoding.EncodeToString
	read := func(raw []byte) (*halves, *person, error) {
		p := &person{secret: passphrase}
		h, err := readPairFile(raw, func() (string, error) { return p.Secret("") })
		return h, p, err
	}
	h, _, err := read(closed(t, good, 10))
	if err != nil || !h.private.Public().Equal(o.pair.Public()) {
		t.Fatal(err)
	}
	zero := make([]byte, 48)
	for name, content := range map[string]string{
		"a line end":       good + "\n",
		"a blank":          strings.Replace(good, ":", ": ", 1),
		"another version":  strings.Replace(good, `"version":1`, `"version":2`, 1),
		"an unknown one":   strings.Replace(good, "{", `{"a":1,`, 1),
		"twice":            strings.Replace(good, "}", `,"version":1}`, 1),
		"one missing":      strings.Replace(good, `,"version":1`, "", 1),
		"another case":     strings.Replace(good, `"version"`, `"Version"`, 1),
		"a short seed":     strings.Replace(good, b64(o.seed), b64(o.seed[1:]), 1),
		"a P-384 of zero":  strings.Replace(good, b64(o.private), b64(zero), 1),
		"another public":   strings.Replace(good, b64(o.pair.Public().P384()), b64(other.pair.Public().P384()), 1),
		"another ML-KEM":   strings.Replace(good, b64(o.pair.Public().MLKEM1024()), b64(other.pair.Public().MLKEM1024()), 1),
		"no JSON":          "hello",
		"nothing":          "",
		"more than it may": good + strings.Repeat(" ", maxPairContent),
	} {
		if content == good {
			t.Fatalf("%s changes nothing", name)
		}
		if _, _, err := read(closed(t, content, 10)); !errors.Is(err, ErrKeys) {
			t.Errorf("%s: %v", name, err)
		} else if strings.Contains(err.Error(), b64(o.seed)[:20]) {
			t.Errorf("%s: the error holds the seed", name)
		}
	}
	k := hybrid(t)
	for name, raw := range map[string][]byte{"no age file": []byte("x"), "for a key": encrypted(t, good, k.Recipient()), "too large": make([]byte, maxPairFile+1)} {
		if _, p, err := read(raw); !errors.Is(err, ErrKeys) || len(p.asked) != 0 {
			t.Errorf("%s: %v, the passphrase was asked for %d times", name, err, len(p.asked))
		}
	}
	dir := t.TempDir()
	file := put(t, dir, "f.age", seal(t, "id", "x", sealedfile.ToPair(o.pair.Public())))
	run(Env{UI: &person{secret: "another passphrase of a test"}}, "open", "--pair", put(t, dir, "key", closed(t, good, 10)), file).want(t, 2, "does not open")
}

func TestTheRecord(t *testing.T) {
	o, other := newOwn(t), newOwn(t)
	dir := t.TempDir()
	record := func(name string, p *pair.Public) string {
		return put(t, dir, name, fmt.Appendf(nil, `{"mlkem1024":"%s","p384":"%s","version":1}`, base64.StdEncoding.EncodeToString(p.MLKEM1024()), base64.StdEncoding.EncodeToString(p.P384())))
	}
	key := put(t, dir, "key", closed(t, o.content(), 10))
	file := put(t, dir, "f.age", seal(t, "id", "x", sealedfile.ToPair(o.pair.Public())))
	run(Env{}, "open", "--pair", key, "--record", record("own", o.pair.Public()), file).want(t, 0)
	run(Env{}, "open", "--pair", key, "--record", record("other", other.pair.Public()), file).want(t, 2, "another pair")
	run(Env{}, "open", "--pair", key, "--record", put(t, dir, "bad", []byte("{}")), file).want(t, 2, "no record")
	id := put(t, dir, "id", []byte(hybrid(t).String()))
	run(Env{}, "open", "--identity", id, "--record", record("own", o.pair.Public()), file).want(t, 2, "there is none")
}

func TestIdentitiesOfAge(t *testing.T) {
	k, o := hybrid(t), newOwn(t)
	dir := t.TempDir()
	line := run(Env{}, "identity", "--pair", put(t, dir, "key", closed(t, o.content(), 10)))
	line.want(t, 0, "AGE-PLUGIN-ATOOM-1")
	put(t, dir, "in/a.age", seal(t, "a", "x", sealedfile.ToAge(k.Recipient())))
	put(t, dir, "in/b.age", seal(t, "b", "x", sealedfile.ToPair(o.pair.Public())))
	both := "# two keys\n\n" + k.String() + "\n" + line.out
	run(Env{}, "open", "--identity", put(t, dir, "both", []byte(both)), dir+"/in").want(t, 0, "2 opened")
	run(Env{}, "open", "--identity", put(t, dir, "one", []byte(k.String())), dir+"/in").want(t, 1, "1 opened, 1 FAILED")
	run(Env{}, "open", "--identity", put(t, dir, "closed", closed(t, k.String()+"\n", 10)), dir+"/in/a.age").want(t, 0, "1 opened")
	secret := "AGE-SECRET-KEY-PQ-1SECRETSECRET" //nolint:gosec // no identity: a line that looks like one
	for _, bad := range []string{"", secret, "AGE-PLUGIN-OTHER-1QQQQ", strings.Replace(line.out, "1Q", "1P", 1)} {
		r := run(Env{}, "open", "--identity", put(t, dir, "bad", []byte(bad)), dir+"/in")
		r.want(t, 2)
		if bad != "" && strings.Contains(r.out+r.err, strings.TrimSpace(bad)) {
			t.Error("the identity is in the message")
		}
	}
}

func TestNewerHeaders(t *testing.T) {
	old, next := hybrid(t), hybrid(t)
	dir := t.TempDir()
	file := seal(t, "id", "content", sealedfile.ToAge(old.Recipient()))
	header, err := age.ExtractHeader(bytes.NewReader(file))
	if err != nil {
		t.Fatal(err)
	}
	newer, err := sealedfile.NewHeader(ctx, header, []sealedfile.Identity{sealedfile.WithAge(old)}, sealedfile.Options{ID: "id", Recovery: []sealedfile.Recipient{sealedfile.ToAge(next.Recipient())}})
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	w, err := sealedfile.NewListWriter(&b)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := w.Add(newer); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	key, in := put(t, dir, "key", []byte(next.String())), put(t, dir, "f.age", file)
	run(Env{}, "open", "--identity", key, in).want(t, 1, "no key")
	run(Env{}, "open", "--identity", key, "--newer", put(t, dir, "list", b.Bytes()), in).want(t, 0)
	run(Env{}, "open", "--identity", key, "--newer", put(t, dir, "cut", b.Bytes()[:b.Len()-3]), in).want(t, 1, "NOT FINISHED", "the list")
}

// paperOf writes a paper as the form says, with own code.
func paperOf(name string, seed []byte) []string {
	k, _ := mlkem.NewDecapsulationKey1024(seed)
	sum := sha256.Sum256(k.EncapsulationKey().Bytes())
	lines := []string{name + " recovery paper, version 1", "key: A", "public half: " + hex.EncodeToString(sum[:4])}
	for n := 1; n <= 8; n++ {
		octets := seed[(n-1)*8 : n*8]
		check := sha256.Sum256(append([]byte(name+" recovery paper v1"+string(rune(n))), octets...))
		bits := "0"
		for _, o := range octets {
			bits += fmt.Sprintf("%08b", o)
		}
		bits += fmt.Sprintf("%08b%08b", check[0], check[1])[:15]
		var l strings.Builder
		for i := 0; i < 80; i += 5 {
			var v int
			_, _ = fmt.Sscanf(bits[i:i+5], "%b", &v)
			if i%20 == 0 && i > 0 {
				l.WriteByte(' ')
			}
			l.WriteByte(alphabet[v])
		}
		lines = append(lines, fmt.Sprintf("%d  %s", n, l.String()))
	}
	return lines
}

func TestThePaper(t *testing.T) {
	seed := make([]byte, 64)
	for i := range seed {
		seed[i] = byte(i)
	}
	lines := paperOf("some company's", seed)
	read := func(l []string) ([]byte, error) { return readPaper(strings.NewReader(strings.Join(l, "\n")), nil) }
	change := func(n int, f func(string) string) []string {
		l := append([]string(nil), lines...)
		l[n] = f(l[n])
		return l
	}
	for name, l := range map[string][]string{
		"as written":     lines,
		"lower case":     strings.Split(strings.ToLower(strings.Join(lines, "\n")), "\n"),
		"O, I and L":     strings.Split(strings.NewReplacer("0", "O", "1", "l").Replace(strings.Join(lines[3:], "\n")), "\n"),
		"no number":      change(4, func(s string) string { return s[3:] }),
		"with hyphens":   change(4, func(s string) string { return "2  " + strings.ReplaceAll(s[3:], " ", "-") }),
		"an empty line":  change(4, func(s string) string { return "\n" + s }),
		"another number": nil,
	} {
		if name == "another number" {
			continue
		}
		if name == "O, I and L" {
			for i := range l { // the number in front stays a number
				l[i] = fmt.Sprint(i+1) + l[i][1:]
			}
			l = append(append([]string(nil), lines[:3]...), l...)
		}
		if got, err := read(l); err != nil || !bytes.Equal(got, seed) {
			t.Errorf("%s: %v", name, err)
		}
	}
	swap := append([]string(nil), lines...)
	swap[3], swap[4] = "1  "+lines[4][3:], "2  "+lines[3][3:]
	for name, l := range map[string][]string{
		"two lines in each other's place": swap,
		"one character":                   change(5, func(s string) string { return s[:4] + "Z" + s[5:] }),
		"another number":                  change(5, func(s string) string { return "7" + s[1:] }),
		"a U":                             change(5, func(s string) string { return s[:4] + "U" + s[5:] }),
		"a first character above F":       change(5, func(s string) string { return "3  G" + s[4:] }),
		"too short":                       change(5, func(s string) string { return s[:len(s)-1] }),
		"another public half":             change(2, func(string) string { return "public half: 00000000" }),
		"another name":                    change(0, func(s string) string { return "x" + s }),
		"another version":                 change(0, func(s string) string { return strings.Replace(s, "version 1", "version 2", 1) }),
		"seven lines":                     lines[:10],
		"nothing":                         nil,
	} {
		got, err := read(l)
		if !errors.Is(err, ErrKeys) || got != nil {
			t.Errorf("%s: %v", name, err)
		}
		if err != nil && strings.Contains(err.Error(), "0G28") {
			t.Errorf("%s: the error holds a line", name)
		}
	}
	// A person who types is asked again for a line that is wrong.
	typed := append(append(append([]string(nil), lines[:5]...), "3  what was that"), lines[5:]...)
	var asked strings.Builder
	got, err := readPaper(strings.NewReader(strings.Join(typed, "\n")), func(q string) { asked.WriteString(q) })
	if err != nil || !bytes.Equal(got, seed) || strings.Count(asked.String(), "Line 3: ") != 2 || strings.Count(asked.String(), "Line 4: ") != 1 {
		t.Errorf("%v\n%s", err, asked.String())
	}
}

// card is a simulated card with a key for the pair in slot 89.
func card(t *testing.T) (*yubikeytest.Sim, cardPlace) {
	t.Helper()
	place := cardPlace{serial: 1234567, slot: 0x89}
	o := cardOptions(place)
	o.AllowFactoryDefaults = true // the test makes the key; the program does not
	sim := yubikeytest.New(t, yubikeytest.Options{Service: &o})
	if _, err := sim.Service().Ensure(ctx, connect.NewRequest(&keyv1alpha1.EnsureRequest{Purpose: cardPurpose, Algorithm: "ECDH-P384"})); err != nil {
		t.Fatal(err)
	}
	return sim, place
}

func simulated(s *yubikey.Service, u UI) func(context.Context, cardPlace) (*cardHalf, error) {
	return func(ctx context.Context, p cardPlace) (*cardHalf, error) {
		h, err := halfOf(ctx, s, p, u)
		if err == nil {
			h.close = func() {}
		}
		return h, err
	}
}

func TestACardAndAPaper(t *testing.T) {
	sim, place := card(t)
	seed := newOwn(t).seed
	dir := t.TempDir()
	paper := put(t, dir, "paper", []byte(strings.Join(paperOf("test", seed), "\n")))
	p := &person{secret: "123456"}
	e := Env{UI: p, card: simulated(sim.Service(), p)}
	half, err := e.card(ctx, place)
	if err != nil {
		t.Fatal(err)
	}
	h, err := withCard(seed, half)
	if err != nil {
		t.Fatal(err)
	}
	in := filepath.Join(dir, "in")
	for _, id := range []string{"a", "b"} {
		put(t, in, id+".age", seal(t, id, "content of "+id, sealedfile.ToPair(h.private.Public())))
	}
	source := []string{"--card", "1234567", "--paper", paper}
	run(e, append(append([]string{"open"}, source...), in)...).want(t, 0, "2 opened")
	if len(p.asked) != 1 || !strings.Contains(p.asked[0], "tries left") {
		t.Errorf("asked: %q", p.asked)
	}
	line := run(e, append([]string{"identity"}, source...)...)
	line.want(t, 0, "AGE-PLUGIN-ATOOM-1")
	identity := put(t, dir, "identity", []byte(line.out))
	run(e, "open", "--identity", identity, in).want(t, 0, "2 opened")

	// Nobody touches the card: the run stops, and does not try the next file.
	sim.NoTouch()
	r := run(e, append(append([]string{"open"}, source...), in)...)
	r.want(t, 1, "NOT FINISHED", "0 opened, 1 FAILED")
	if strings.Contains(r.out, `"b.age"`) {
		t.Errorf("it went on:\n%s", r.out)
	}
	sim.Touch()

	// A wrong PIN spends one try and is not sent again.
	if err := sim.Service().Unlocker().Lock(ctx); err != nil {
		t.Fatal(err)
	}
	before := sim.State().PIN.TriesLeft
	p.secret = "654321"
	run(e, append(append([]string{"open"}, source...), in)...).want(t, 1, "refused the PIN", "NOT FINISHED")
	if after := sim.State().PIN.TriesLeft; after != before-1 {
		t.Errorf("%d tries before, %d after", before, after)
	}
	// Another card in the slot of this identity.
	half.public, err = ecdh.P384().NewPublicKey(newOwn(t).pair.Public().P384())
	if err != nil {
		t.Fatal(err)
	}
	if h, err = withCard(seed, half); err != nil {
		t.Fatal(err)
	}
	run(e, "open", "--identity", put(t, dir, "another", []byte(h.line())), in).want(t, 2, "another key")
}

func TestTheCallAndTheHardening(t *testing.T) {
	for _, args := range [][]string{
		nil, {"nothing"}, {"open"}, {"open", "file"}, {"open", "--pair", "a", "--identity", "b", "file"}, {"open", "--card", "5", "file"}, {"open", "--paper", "a", "file"},
		{"open", "--card", "4294967296", "--paper", "a", "file"}, {"identity", "--pair", "a", "file"}, {"identity", "--to", "x", "--pair", "a"}, {"open", "--pair", "/nonexistent", "f"},
	} {
		run(Env{}, args...).want(t, 2)
	}
	run(Env{}, "help").want(t, 0, "THE LINE IS SECRET")
	run(Env{Version: "v9"}, "version").want(t, 0, "v9")

	k := hybrid(t)
	dir := t.TempDir()
	key, file := put(t, dir, "key", []byte(k.String())), put(t, dir, "f.age", seal(t, "id", "x", sealedfile.ToAge(k.Recipient())))
	swap := func() error { return &harden.StepError{Step: harden.StepMemoryLock, Err: errors.New("there is swap")} }
	run(Env{Harden: swap}, "open", "--identity", key, file).want(t, 2, "there is swap", "--allow-swap")
	run(Env{Harden: swap}, "open", "--allow-swap", "--identity", key, file).want(t, 0)
	dumps := func() error { return &harden.StepError{Step: harden.StepDumpable, Err: errors.New("dumps")} }
	run(Env{Harden: dumps}, "open", "--allow-swap", "--identity", key, file).want(t, 2, "dumps")
}

// TestAPlainAgeProgram runs the real age with this program as its plugin, and the restore as the page of the form says it.
func TestAPlainAgeProgram(t *testing.T) {
	goTool, err := exec.LookPath("go")
	if err != nil || runtime.GOOS != "linux" {
		t.Skip("it needs go to build with, and head of GNU")
	}
	dir := t.TempDir()
	build := func(out, pkg string) {
		c := exec.Command(goTool, "build", "-o", filepath.Join(dir, "bin", out), pkg) //nolint:gosec // built from the module of this test
		if b, err := c.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v\n%s", pkg, err, b)
		}
	}
	build("age", "filippo.io/age/cmd/age")
	build("age-plugin-atoom", "./cmd/unseal")
	o, other := newOwn(t), newOwn(t)
	content := strings.Repeat("a dump\n", 30_000)
	file := put(t, dir, "f.age", seal(t, "id", content, sealedfile.ToPair(o.pair.Public()), sealedfile.ToAge(hybrid(t).Recipient())))
	identity := func(name string, o own) string {
		return put(t, dir, name, []byte(run(Env{}, "identity", "--pair", put(t, dir, name+".pair", closed(t, o.content(), 10))).out))
	}
	restore := func(identity, file string) (string, error) {
		c := exec.Command("sh", "-c", `age -d -i "$1" -o plain "$2" && tail -n +2 plain | head -c -91`, "sh", identity, file) //nolint:gosec // fixed text
		c.Dir, c.Env = dir, append(os.Environ(), "PATH="+filepath.Join(dir, "bin")+":"+os.Getenv("PATH"))
		var errs bytes.Buffer
		c.Stderr = &errs
		b, err := c.Output()
		if err != nil {
			err = fmt.Errorf("%w: %s", err, errs.String())
		}
		return string(b), err
	}
	if got, err := restore(identity("own", o), file); err != nil || got != content {
		t.Errorf("%d octets, %v", len(got), err)
	}
	if _, err := restore(identity("other", other), file); err == nil || !strings.Contains(err.Error(), "no identity matched") {
		t.Errorf("another pair: %v", err)
	}
	if _, err := restore(identity("own", o), put(t, dir, "plain.age", encrypted(t, "x", hybrid(t).Recipient()))); err == nil {
		t.Error("a file of another form was opened")
	}
}
