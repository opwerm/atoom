package sealedfile

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/mlkem"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"strings"
	"testing"
	"testing/iotest"

	"filippo.io/age"

	"atoom.id/key/pair"
)

var ctx = context.Background()

func hybrid(t testing.TB) *age.HybridIdentity {
	t.Helper()
	k, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// newPair is a pair whose P-384 half counts how often it was asked, and answers with fail when that is set.
func newPair(t testing.TB) (p *pair.Private, asked *int, fail *error) {
	t.Helper()
	pq, err := mlkem.GenerateKey1024()
	if err != nil {
		t.Fatal(err)
	}
	ec, err := ecdh.P384().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	asked, fail = new(int), new(error)
	p, err = pair.NewPrivate(pq.Bytes(), ec.PublicKey(), func(_ context.Context, peer *ecdh.PublicKey) ([]byte, error) {
		*asked++
		if *fail != nil {
			return nil, *fail
		}
		return ec.ECDH(peer)
	})
	if err != nil {
		t.Fatal(err)
	}
	return p, asked, fail
}

// block is a seal block in memory: it keeps what it sealed.
func block(away *error) *Service {
	kept := map[string][]byte{}
	return &Service{
		Purpose: "data", Scope: "tenant-1",
		Seal: func(_ context.Context, address [][]byte, value []byte) ([]byte, error) {
			if *away != nil {
				return nil, *away
			}
			envelope := make([]byte, envelopeSize)
			_, _ = rand.Read(envelope)
			kept[string(bytes.Join(append(address, envelope), []byte{0}))] = bytes.Clone(value)
			return envelope, nil
		},
		Open: func(_ context.Context, address [][]byte, envelope []byte) ([]byte, error) {
			if *away != nil {
				return nil, *away
			}
			if v, ok := kept[string(bytes.Join(append(address, envelope), []byte{0}))]; ok {
				return bytes.Clone(v), nil
			}
			return nil, ErrKey
		},
	}
}

func seal(t testing.TB, content []byte, o Options) ([]byte, Sum) {
	t.Helper()
	var out bytes.Buffer
	w, err := Create(ctx, &out, o)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(w, bytes.NewReader(content)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes(), w.Sum()
}

func header(t testing.TB, file []byte) []byte {
	t.Helper()
	h, err := age.ExtractHeader(bytes.NewReader(file))
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func octets(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

// Every size around a border of a piece, with every kind of recipient: each key opens alone, by offset and as a stream, and the sizes and sums are right.
func TestEachKeyOpensTheFileAlone(t *testing.T) {
	recovery, readers := hybrid(t), hybrid(t)
	p, _, _ := newPair(t)
	var away error
	svc := block(&away)
	o := Options{
		ID: "file 1 / é", Fields: map[string]string{"name": "a \"b\" <c>\nd", "time": "2026-12-27T03:00:00Z", "": "é"},
		Recovery: []Recipient{ToAge(recovery.Recipient()), ToPair(p.Public())}, Readers: []Recipient{ToAge(readers.Recipient()), ToService(svc)},
	}
	first, err := o.firstLine()
	if err != nil {
		t.Fatal(err)
	}
	const piece = 64 << 10
	border := piece - len(first) - lastLineSize
	for _, size := range []int{0, 1, border - 1, border, border + 1, border + lastLineSize - 1, border + lastLineSize, piece, 2 * piece, 3*piece + 17} {
		content := octets(size)
		want, err := SealedSize(ctx, o, int64(size))
		if err != nil {
			t.Fatal(err)
		}
		file, sum := seal(t, content, o)
		if int64(len(file)) != want || sum.SealedSize != want || sum.SealedSHA256 != fmt.Sprintf("%x", sha256.Sum256(file)) ||
			sum.Size != int64(size) || sum.SHA256 != fmt.Sprintf("%x", sha256.Sum256(content)) || sum.HeaderSize != int64(len(header(t, file))) {
			t.Fatalf("size %d: %+v, file %d, said before %d", size, sum, len(file), want)
		}
		for name, i := range map[string]Identity{"age": WithAge(recovery), "pair": WithPair(p), "reader": WithAge(readers), "service": WithService(svc)} {
			f, err := Open(ctx, bytes.NewReader(file), int64(len(file)), o.ID, []Identity{WithAge(hybrid(t)), i})
			if err != nil {
				t.Fatalf("size %d, %s: %v", size, name, err)
			}
			if !maps.Equal(f.Fields, o.Fields) || f.Size != int64(size) || f.SHA256 != sum.SHA256 || f.Verify() != nil {
				t.Fatalf("size %d, %s: %+v", size, name, f)
			}
			if got, err := io.ReadAll(f.Content()); err != nil || !bytes.Equal(got, content) {
				t.Fatalf("size %d, %s, by offset: %d octets, %v", size, name, len(got), err)
			}
			if size > 100 {
				part := make([]byte, 50)
				if _, err := f.Content().ReadAt(part, int64(size)-50); err != nil && !errors.Is(err, io.EOF) || !bytes.Equal(part, content[size-50:]) {
					t.Fatalf("size %d, %s, the end: %v", size, name, err)
				}
			}
			s, err := OpenStream(ctx, bytes.NewReader(file), o.ID, []Identity{i})
			if err != nil {
				t.Fatal(err)
			}
			if got, err := io.ReadAll(s); err != nil || !bytes.Equal(got, content) || !maps.Equal(s.Fields, o.Fields) {
				t.Fatalf("size %d, %s, stream: %d octets, %v", size, name, len(got), err)
			}
		}
	}
}

// The reader of a stream keeps the rules of io.Reader, also when the octets come one by one.
func TestTheStreamIsAReader(t *testing.T) {
	k := hybrid(t)
	content := octets(3000)
	file, _ := seal(t, content, Options{ID: "x", Recovery: []Recipient{ToAge(k.Recipient())}})
	s, err := OpenStream(ctx, iotest.OneByteReader(bytes.NewReader(file)), "x", []Identity{WithAge(k)})
	if err != nil {
		t.Fatal(err)
	}
	if err := iotest.TestReader(s, content); err != nil {
		t.Fatal(err)
	}
}

// A plain age reader, which knows nothing of this package, gives the two lines and the content.
func TestAPlainAgeReaderOpensTheFile(t *testing.T) {
	k := hybrid(t)
	content := []byte("one\ntwo\n\nend 5 x\n")
	var away error
	file, sum := seal(t, content, Options{ID: "x", Fields: map[string]string{"name": "n"}, Recovery: []Recipient{ToAge(k.Recipient())}, Readers: []Recipient{ToService(block(&away))}})
	r, err := age.Decrypt(bytes.NewReader(file), k)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(r)
	want := "atoom-sealed-file-v1 {\"name\":\"n\"}\n" + string(content) + "\nend 00000000000000000017 " + sum.SHA256 + "\n"
	if err != nil || string(got) != want {
		t.Fatalf("%q, want %q (%v)", got, want, err)
	}
}

func TestTheHeaderIsReadWithoutAKey(t *testing.T) {
	k := hybrid(t)
	p, _, _ := newPair(t)
	var away error
	file, _ := seal(t, nil, Options{ID: "x", Recovery: []Recipient{ToAge(k.Recipient()), ToPair(p.Public())}, Readers: []Recipient{ToService(block(&away))}})
	h, err := ReadHeader(header(t, file))
	if err != nil || h.ID != "x" || len(h.Recipients) != 3 {
		t.Fatalf("%+v, %v", h, err)
	}
	if r := h.Recipients; r[0].Kind != kindAge || r[1].Kind != kindPair || r[1].Args[0] != p.Public().Label() || r[2].Kind != kindService || strings.Join(r[2].Args, " ") != "data tenant-1" {
		t.Fatalf("%+v", h.Recipients)
	}
}

// Another file under this name is refused before any key is asked for.
func TestAnotherIdIsRefusedBeforeAnyKey(t *testing.T) {
	p, asked, _ := newPair(t)
	file, _ := seal(t, []byte("x"), Options{ID: "a", Recovery: []Recipient{ToPair(p.Public())}})
	if _, err := Open(ctx, bytes.NewReader(file), int64(len(file)), "b", []Identity{WithPair(p)}); !errors.Is(err, ErrID) {
		t.Errorf("Open: %v", err)
	}
	if _, err := OpenStream(ctx, bytes.NewReader(file), "b", []Identity{WithPair(p)}); !errors.Is(err, ErrID) {
		t.Errorf("OpenStream: %v", err)
	}
	if *asked != 0 {
		t.Errorf("the card was asked %d times", *asked)
	}
	other, _, _ := newPair(t)
	if _, err := Open(ctx, bytes.NewReader(file), int64(len(file)), "a", []Identity{WithPair(other), WithAge(hybrid(t))}); !errors.Is(err, ErrKey) {
		t.Errorf("another key: %v", err)
	}
}

// A card that nobody touched and a service that is away are not a wrong key: they stop the reading, and nothing else is asked.
func TestAnAnswerThatDoesNotComeIsNotAWrongKey(t *testing.T) {
	k := hybrid(t)
	p, _, fail := newPair(t)
	var away error
	svc := block(&away)
	file, _ := seal(t, []byte("x"), Options{ID: "a", Recovery: []Recipient{ToAge(k.Recipient()), ToPair(p.Public())}, Readers: []Recipient{ToService(svc)}})
	untouched, down := errors.New("nobody touched the card"), errors.New("the service is away")
	*fail, away = untouched, down
	for want, i := range map[error]Identity{untouched: WithPair(p), down: WithService(svc)} {
		if _, err := Open(ctx, bytes.NewReader(file), int64(len(file)), "a", []Identity{i, WithAge(k)}); !errors.Is(err, want) || errors.Is(err, ErrKey) {
			t.Errorf("%v, want %v", err, want)
		}
	}
	if _, err := Create(ctx, io.Discard, Options{ID: "a", Recovery: []Recipient{ToAge(k.Recipient())}, Readers: []Recipient{ToService(svc)}}); err == nil {
		t.Error("a file was begun while its service is away")
	}
	if _, err := SealedSize(ctx, Options{ID: "a", Recovery: []Recipient{ToAge(k.Recipient())}, Readers: []Recipient{ToService(svc)}}, 1); err != nil {
		t.Errorf("SealedSize asked the service: %v", err)
	}
}

// A file that was cut anywhere, or has one changed bit anywhere, never reads as complete.
func TestADamagedFileNeverReadsAsComplete(t *testing.T) {
	k := hybrid(t)
	content := octets(64<<10 + 500)
	file, _ := seal(t, content, Options{ID: "a", Recovery: []Recipient{ToAge(k.Recipient())}})
	ids := []Identity{WithAge(k)}
	check := func(t *testing.T, name string, bad []byte) {
		t.Helper()
		if f, err := Open(ctx, bytes.NewReader(bad), int64(len(bad)), "a", ids); err == nil && f.Verify() == nil {
			t.Errorf("%s: by offset it is complete", name)
		}
		if s, err := OpenStream(ctx, bytes.NewReader(bad), "a", ids); err == nil {
			if got, err := io.ReadAll(s); err == nil || !bytes.HasPrefix(content, got) {
				t.Errorf("%s: the stream gave %d octets, %v", name, len(got), err)
			}
		}
	}
	places := make([]int, 0, 4000)
	for at := 0; at < 3000; at++ { // the header, the nonce and the first line octet by octet, then some of the rest
		places = append(places, at)
	}
	for at := 3000; at < len(file)-200; at += 997 {
		places = append(places, at)
	}
	for at := len(file) - 200; at < len(file); at++ {
		places = append(places, at)
	}
	const parts = 8
	for part := range parts {
		t.Run(fmt.Sprint("part ", part), func(t *testing.T) {
			t.Parallel()
			for n := part; n < len(places); n += parts {
				at := places[n]
				check(t, fmt.Sprintf("cut to %d", at), file[:at])
				bad := bytes.Clone(file)
				bad[at] ^= 1 << (at % 8)
				check(t, fmt.Sprintf("a changed bit at %d", at), bad)
			}
		})
	}
	check(t, "one octet more", append(bytes.Clone(file), 0))
	if f, err := Open(ctx, bytes.NewReader(file[:len(file)-1]), int64(len(file)-1), "a", ids); err == nil {
		t.Errorf("a cut file was opened by offset: %+v", f)
	}
}

// What an age file of somebody else holds is not taken for the form, although the key opens it: each case is a whole and authentic age file.
func TestAnAuthenticFileOfAnotherFormIsRefused(t *testing.T) {
	k := hybrid(t)
	sum := func(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }
	good := Form + " {}\nabc\nend 00000000000000000003 " + sum("abc") + "\n"
	for name, plain := range map[string]string{
		"nothing": "", "no line": strings.Repeat("x", 20_000), "another form": strings.Replace(good, "-v1", "-v2", 1),
		"no fields": strings.Replace(good, "{}", "", 1), "a list": strings.Replace(good, "{}", "[]", 1), "a number": strings.Replace(good, "{}", `{"a":1}`, 1),
		"a name twice": strings.Replace(good, "{}", `{"a":"1","a":"2"}`, 1), "deeper": strings.Replace(good, "{}", `{"a":{"b":"c"}}`, 1), "two objects": strings.Replace(good, "{}", "{} {}", 1),
		"no last line": Form + " {}\nabc", "only the first line": Form + " {}\n", "another size": strings.Replace(good, "003 ", "004 ", 1),
		"another sum": strings.Replace(good, sum("abc"), sum("abd"), 1), "large letters": strings.Replace(good, sum("abc"), strings.ToUpper(sum("abc")), 1),
		"a sign": strings.Replace(good, " 0000", " +000", 1), "one octet behind": good + "x", "another word": strings.Replace(good, "\nend ", "\nfin ", 1),
	} {
		var out bytes.Buffer
		w, err := age.Encrypt(&out, idStanza("a"), k.Recipient())
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(w, plain)
		_ = w.Close()
		f, err := Open(ctx, bytes.NewReader(out.Bytes()), int64(out.Len()), "a", []Identity{WithAge(k)})
		if err == nil {
			err = f.Verify()
		}
		s, err2 := OpenStream(ctx, &out, "a", []Identity{WithAge(k)})
		if err2 == nil {
			_, err2 = io.ReadAll(s)
		}
		for way, err := range map[string]error{"by offset": err, "stream": err2} {
			if !errors.Is(err, ErrForm) && !errors.Is(err, ErrDamaged) {
				t.Errorf("%s, %s: %v", name, way, err)
			}
		}
	}
	for name, ids := range map[string][]age.Recipient{"no id": {k.Recipient()}, "two ids": {idStanza("a"), idStanza("a"), k.Recipient()}, "a long id": {idStanza(strings.Repeat("a", 256)), k.Recipient()}} {
		var out bytes.Buffer
		if _, err := age.Encrypt(&out, ids...); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadHeader(out.Bytes()); !errors.Is(err, ErrForm) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestWhatIsRefusedBeforeAnythingIsWritten(t *testing.T) {
	k := ToAge(hybrid(t).Recipient())
	var away error
	svc := block(&away)
	spaced := *svc
	spaced.Purpose = "a b"
	dash := *svc
	dash.Scope = "-"
	for name, o := range map[string]Options{
		"no id":                   {Recovery: []Recipient{k}},
		"a long id":               {ID: strings.Repeat("a", 256), Recovery: []Recipient{k}},
		"no recovery key":         {ID: "a", Readers: []Recipient{k}},
		"a service as recovery":   {ID: "a", Recovery: []Recipient{ToService(svc)}},
		"an empty recipient":      {ID: "a", Recovery: []Recipient{{}}},
		"no pair":                 {ID: "a", Recovery: []Recipient{ToPair(nil)}},
		"a service with no calls": {ID: "a", Recovery: []Recipient{k}, Readers: []Recipient{ToService(&Service{Purpose: "p"})}},
		"a purpose with a space":  {ID: "a", Recovery: []Recipient{k}, Readers: []Recipient{ToService(&spaced)}},
		"a scope that is a dash":  {ID: "a", Recovery: []Recipient{k}, Readers: []Recipient{ToService(&dash)}},
		"long fields":             {ID: "a", Recovery: []Recipient{k}, Fields: map[string]string{"a": strings.Repeat("x", MaxFirstLine)}},
		"a field that is no text": {ID: "a", Recovery: []Recipient{k}, Fields: map[string]string{"a": "\xff"}},
	} {
		var out bytes.Buffer
		if _, err := Create(ctx, &out, o); !errors.Is(err, ErrOptions) || out.Len() != 0 {
			t.Errorf("%s: %v, %d octets written", name, err, out.Len())
		}
		if _, err := SealedSize(ctx, o, 0); !errors.Is(err, ErrOptions) {
			t.Errorf("%s: SealedSize: %v", name, err)
		}
	}
	// The longest first line is written and read.
	long := Options{ID: "a", Recovery: []Recipient{k}, Fields: map[string]string{"a": strings.Repeat("x", MaxFirstLine-len(Form)-len(` {"a":""}`)-1)}}
	if line, err := long.firstLine(); err != nil || len(line) != MaxFirstLine {
		t.Fatalf("%d, %v", len(line), err)
	}
}

// A new recovery key without touching the file: the newer header opens it, by offset and as a stream, and the old one still does.
func TestANewerHeader(t *testing.T) {
	old, neu := hybrid(t), hybrid(t)
	p, _, _ := newPair(t)
	content := octets(1000)
	o := Options{ID: "a", Recovery: []Recipient{ToAge(old.Recipient())}}
	file, _ := seal(t, content, o)
	to := Options{ID: "a", Recovery: []Recipient{ToAge(neu.Recipient())}, Readers: []Recipient{ToPair(p.Public())}}
	newer, err := NewHeader(ctx, header(t, file), []Identity{WithAge(old)}, to)
	if err != nil {
		t.Fatal(err)
	}
	reads := func(i Identity, headers ...[]byte) error {
		f, err := Open(ctx, bytes.NewReader(file), int64(len(file)), "a", []Identity{i}, headers...)
		if err != nil {
			return err
		}
		s, err := OpenStream(ctx, bytes.NewReader(file), "a", []Identity{i}, headers...)
		if err != nil {
			return err
		}
		if got, err := io.ReadAll(s); err != nil || !bytes.Equal(got, content) {
			return fmt.Errorf("stream: %d octets, %w", len(got), err)
		}
		return f.Verify()
	}
	if err := reads(WithAge(neu)); !errors.Is(err, ErrKey) {
		t.Errorf("the new key without the newer header: %v", err)
	}
	for name, i := range map[string]Identity{"new": WithAge(neu), "pair": WithPair(p), "old": WithAge(old)} {
		if err := reads(i, newer); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A header after the newer one, opened with the new key.
	third := hybrid(t)
	next, err := NewHeader(ctx, header(t, file), []Identity{WithAge(neu)}, Options{ID: "a", Recovery: []Recipient{ToAge(third.Recipient())}}, newer)
	if err != nil || reads(WithAge(third), next, newer) != nil {
		t.Errorf("a third header: %v", err)
	}
	if _, err := NewHeader(ctx, header(t, file), []Identity{WithAge(third)}, to); !errors.Is(err, ErrKey) {
		t.Errorf("a new header without a key: %v", err)
	}

	// The same id sealed again, with another key: an entry of the first sealing opens, does not fit and is passed over. So are entries that are damaged or
	// of another file.
	first := newer
	file, _ = seal(t, content, o)
	fits, err := NewHeader(ctx, header(t, file), []Identity{WithAge(old)}, to)
	if err != nil {
		t.Fatal(err)
	}
	otherFile, _ := seal(t, content, Options{ID: "b", Recovery: to.Recovery})
	broken := bytes.Clone(fits)
	broken[len(broken)-5] ^= 1
	for name, headers := range map[string][][]byte{
		"an older sealing first": {first, fits}, "damaged first": {broken, fits}, "another file first": {header(t, otherFile), fits}, "no header first": {nil, []byte("x"), fits},
	} {
		if err := reads(WithAge(neu), headers...); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := reads(WithAge(old), first, broken); err != nil {
		t.Errorf("the header in the file is not reached: %v", err)
	}
	if err := reads(WithAge(neu), first); !errors.Is(err, ErrKey) {
		t.Errorf("only an entry of the older sealing: %v", err)
	}
}

func TestAListOfNewerHeaders(t *testing.T) {
	k := hybrid(t)
	var headers [][]byte
	ids := []string{"a", "i\x9d", "\n end 1"} // the second one is "aZ0", and "end" is base64 too
	end, err := b64.DecodeString("endd")
	if err != nil {
		t.Fatal(err)
	}
	ids = append(ids, string(end))
	for _, id := range ids {
		f, _ := seal(t, nil, Options{ID: id, Recovery: []Recipient{ToAge(k.Recipient())}})
		headers = append(headers, header(t, f))
	}
	var out bytes.Buffer
	w, err := NewListWriter(&out)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range headers {
		offset, length, err := w.Add(h)
		if err != nil || !bytes.Equal(out.Bytes()[offset:offset+length], h) {
			t.Fatalf("the place of an entry: %d, %d, %v", offset, length, err)
		}
	}
	if _, _, err := w.Add([]byte("no header")); !errors.Is(err, ErrForm) {
		t.Errorf("no header was added: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	read := func(list []byte) (got []string, err error) {
		err = ReadList(bytes.NewReader(list), func(id string, h []byte) error {
			if len(got) < len(headers) && !bytes.Equal(h, headers[len(got)]) {
				t.Error("another header")
			}
			got = append(got, id)
			return nil
		})
		return got, err
	}
	list := out.Bytes()
	if got, err := read(list); err != nil || fmt.Sprint(got) != fmt.Sprint(ids) {
		t.Fatalf("%q, %v", got, err)
	}
	for at := range list {
		if _, err := read(list[:at]); !errors.Is(err, ErrForm) {
			t.Fatalf("cut to %d: %v", at, err)
		}
	}
	text := string(list)
	for name, bad := range map[string]string{
		"something behind it": text + "x", "one entry less in the count": strings.Replace(text, "end 4", "end 3", 1), "another form": strings.Replace(text, "-v1\n", "-v2\n", 1),
		"another id": strings.Replace(text, "file YQ ", "file Yg ", 1), "a long line": strings.Replace(text, "file ", "file "+strings.Repeat("a", 600), 1),
		"no length": listForm + "\nfile YQ 0\nend 1\n", "a large length": listForm + "\nfile YQ 99999999\nend 1\n", "a sign": listForm + "\nfile YQ +5\nend 1\n",
	} {
		if _, err := read([]byte(bad)); !errors.Is(err, ErrForm) {
			t.Errorf("%s: %v", name, err)
		}
	}
	enough := errors.New("enough")
	if err := ReadList(bytes.NewReader(list), func(string, []byte) error { return enough }); !errors.Is(err, enough) {
		t.Errorf("each cannot stop: %v", err)
	}
}

// broken fails after some octets.
type brokenDisk struct{ left int }

func (b *brokenDisk) Write(p []byte) (int, error) {
	if len(p) > b.left {
		return 0, errors.New("the disk is full")
	}
	b.left -= len(p)
	return len(p), nil
}

func TestAWriterThatFailedNeverLooksComplete(t *testing.T) {
	k := hybrid(t)
	for _, left := range []int{0, 1900, 10_000, 70_000} {
		w, err := Create(ctx, &brokenDisk{left}, Options{ID: "a", Recovery: []Recipient{ToAge(k.Recipient())}})
		if err != nil {
			continue
		}
		_, _ = w.Write(octets(200_000))
		if err := w.Close(); err == nil || w.Sum() != (Sum{}) {
			t.Errorf("%d octets of room: Close %v, %+v", left, err, w.Sum())
		}
	}
	w, err := Create(ctx, io.Discard, Options{ID: "a", Recovery: []Recipient{ToAge(k.Recipient())}})
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(w.Close(), w.Close()); err != nil {
		t.Errorf("Close twice: %v", err)
	}
	if _, err := w.Write([]byte("x")); err == nil || w.Sum().SHA256 != hex.EncodeToString(sha256.New().Sum(nil)) {
		t.Errorf("a write after Close: %v", err)
	}
}

func sumOf(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }
