package sealedfile

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"strings"
	"testing"
	"testing/iotest"

	"filippo.io/age"
)

// oneRequest reads a range as a host does: it asks the store for the span and opens it. Behind the span lies a reader that fails.
func oneRequest(t testing.TB, p *Parts, file []byte, offset, length int64) ([]byte, error) {
	t.Helper()
	from, n, err := p.Span(offset, length)
	if err != nil {
		return nil, err
	}
	src := io.MultiReader(bytes.NewReader(file[from:from+n]), iotest.ErrReader(errors.New("read behind the span")))
	r, err := p.Range(src, offset, length)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}

func known(t testing.TB, file []byte, s Sum, i ...Identity) *Parts {
	t.Helper()
	p, err := OpenKnown(ctx, file[:s.HeaderSize+16], s, "id", i)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestARangeIsOneRequest(t *testing.T) {
	own, asked, _ := newPair(t)
	places := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // places in a test, the same in every run
	fields := map[string]string{"name": "dump"}
	first := int64(len(Form + ` {"name":"dump"}` + "\n"))
	for _, size := range []int64{
		0, 1, 1000, pieceSize - first - int64(lastLineSize) - 1, pieceSize - first - int64(lastLineSize), pieceSize - first - 1, pieceSize - first, pieceSize - first + 1,
		2*pieceSize - first - int64(lastLineSize), 2*pieceSize - first, 5*pieceSize + 17,
	} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			content := octets(int(size))
			file, s := seal(t, content, Options{ID: "id", Fields: fields, Recovery: []Recipient{ToPair(own.Public())}})
			if s.FirstLineSize != first {
				t.Fatalf("a first line of %d octets, not %d", s.FirstLineSize, first)
			}
			*asked = 0
			p := known(t, file, s, WithPair(own))
			f, err := Open(ctx, bytes.NewReader(file), int64(len(file)), "id", []Identity{WithPair(own)})
			if err != nil {
				t.Fatal(err)
			}
			if *asked != 2 || p.Size() != size {
				t.Fatalf("asked the pair %d times for two openings, size %d", *asked, p.Size())
			}
			ranges := [][2]int64{{0, size}, {0, 0}, {size, 0}, {0, min(1, size)}, {max(size-1, 0), min(1, size)}}
			for _, edge := range []int64{pieceSize - first, 2*pieceSize - first} { // where a piece ends
				if edge+1 <= size {
					ranges = append(ranges, [2]int64{edge - 1, 2}, [2]int64{edge, 1}, [2]int64{edge - 1, 1}, [2]int64{0, edge}, [2]int64{edge, size - edge})
				}
			}
			for range 30 {
				from := places.Int64N(size + 1)
				ranges = append(ranges, [2]int64{from, places.Int64N(size - from + 1)})
			}
			for _, r := range ranges {
				for _, parts := range []*Parts{p, f.Parts()} {
					got, err := oneRequest(t, parts, file, r[0], r[1])
					if err != nil || !bytes.Equal(got, content[r[0]:r[0]+r[1]]) {
						t.Fatalf("range %v: %d octets, %v", r, len(got), err)
					}
				}
			}
			if *asked != 2 {
				t.Errorf("the ranges asked the pair again: %d", *asked)
			}
		})
	}
}

func TestARangeAsksForNoMoreThanItsPieces(t *testing.T) {
	k := hybrid(t)
	file, s := seal(t, octets(5*pieceSize), Options{ID: "id", Recovery: []Recipient{ToAge(k.Recipient())}})
	p := known(t, file, s, WithAge(k))
	from, n, err := p.Span(2*pieceSize-s.FirstLineSize, 2*pieceSize)
	if want := s.HeaderSize + 16 + 2*(pieceSize+16); err != nil || from != want || n != 2*(pieceSize+16) {
		t.Errorf("%d and %d octets, %v", from, n, err)
	}
	for _, bad := range [][2]int64{{-1, 1}, {0, -1}, {0, p.Size() + 1}, {p.Size(), 1}, {p.Size() + 1, 0}, {1, 1<<63 - 1}} {
		if _, _, err := p.Span(bad[0], bad[1]); !errors.Is(err, ErrOptions) {
			t.Errorf("span %v: %v", bad, err)
		}
		if _, err := p.Range(strings.NewReader(""), bad[0], bad[1]); !errors.Is(err, ErrOptions) {
			t.Errorf("range %v: %v", bad, err)
		}
	}
}

func TestADamagedRangeIsAnErrorAndNeverWrongOctets(t *testing.T) {
	k := hybrid(t)
	content := octets(4 * pieceSize)
	file, s := seal(t, content, Options{ID: "id", Recovery: []Recipient{ToAge(k.Recipient())}})
	p := known(t, file, s, WithAge(k))
	start, step := s.HeaderSize+16, int64(pieceSize+16)
	read := func(name string, damaged []byte, want error) {
		t.Helper()
		from, n, _ := p.Span(0, p.Size())
		r, err := p.Range(bytes.NewReader(damaged[from:min(from+n, int64(len(damaged)))]), 0, p.Size())
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(r)
		if !errors.Is(err, want) || !bytes.HasPrefix(content, got) {
			t.Errorf("%s: %d octets, %v", name, len(got), err)
		}
		if _, again := r.Read(make([]byte, 1)); !errors.Is(again, want) {
			t.Errorf("%s: then %v", name, again)
		}
	}
	changed := bytes.Clone(file)
	changed[start+2*step] ^= 1
	read("one bit", changed, ErrDamaged)
	swapped := bytes.Clone(file)
	copy(swapped[start+step:], file[start+2*step:start+3*step])
	copy(swapped[start+2*step:], file[start+step:start+2*step])
	read("two pieces in each other's place", swapped, ErrDamaged)
	read("cut between two pieces", file[:start+2*step], io.ErrUnexpectedEOF)
	read("cut inside a piece", file[:start+2*step+5], io.ErrUnexpectedEOF)
	other, _ := seal(t, content, Options{ID: "id", Recovery: []Recipient{ToAge(k.Recipient())}})
	read("another sealing of the same content", append(bytes.Clone(file[:start]), other[start:]...), ErrDamaged)
}

func TestSizesThatDoNotAgreeAreRefused(t *testing.T) {
	own, asked, _ := newPair(t)
	content := octets(3 * pieceSize)
	file, s := seal(t, content, Options{ID: "id", Recovery: []Recipient{ToPair(own.Public())}})
	head := file[:s.HeaderSize+16]
	open := func(head []byte, s Sum, id string) (*Parts, error) {
		return OpenKnown(ctx, head, s, id, []Identity{WithPair(own)})
	}
	for name, change := range map[string]func(*Sum){
		"size":           func(s *Sum) { s.Size++ },
		"sealed size":    func(s *Sum) { s.SealedSize-- },
		"header":         func(s *Sum) { s.HeaderSize++ },
		"first line":     func(s *Sum) { s.FirstLineSize++ },
		"negative":       func(s *Sum) { s.Size = -1 },
		"no first line":  func(s *Sum) { s.Size, s.FirstLineSize = s.Size+s.FirstLineSize, 0 },
		"a huge content": func(s *Sum) { s.Size = 1<<63 - 1 },
	} {
		wrong := s
		change(&wrong)
		if _, err := open(head, wrong, "id"); !errors.Is(err, ErrForm) {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, h := range map[string][]byte{"nothing": nil, "cut": head[:len(head)-1], "no header": make([]byte, len(head))} {
		if _, err := open(h, s, "id"); !errors.Is(err, ErrForm) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := open(head, s, "other"); !errors.Is(err, ErrID) {
		t.Errorf("another id: %v", err)
	}
	if *asked != 0 {
		t.Errorf("the pair was asked %d times", *asked)
	}
	// Two sizes that are wrong and agree: a range in the first piece finds it.
	wrong := s
	wrong.Size, wrong.FirstLineSize = s.Size-1, s.FirstLineSize+1
	p, err := open(head, wrong, "id")
	if err != nil {
		t.Fatal(err)
	}
	for _, offset := range []int64{0, 100} {
		if got, err := oneRequest(t, p, file, offset, 10); !errors.Is(err, ErrForm) || len(got) != 0 {
			t.Errorf("a moved first line: %d octets, %v", len(got), err)
		}
	}
}

func TestANewerHeaderOpensTheParts(t *testing.T) {
	old, next := hybrid(t), hybrid(t)
	content := octets(100_000)
	file, s := seal(t, content, Options{ID: "id", Recovery: []Recipient{ToAge(old.Recipient())}})
	newer, err := NewHeader(ctx, file[:s.HeaderSize], []Identity{WithAge(old)}, Options{ID: "id", Recovery: []Recipient{ToAge(next.Recipient())}})
	if err != nil {
		t.Fatal(err)
	}
	head := file[:s.HeaderSize+16]
	if _, err := OpenKnown(ctx, head, s, "id", []Identity{WithAge(next)}); !errors.Is(err, ErrKey) {
		t.Errorf("without the newer header: %v", err)
	}
	p, err := OpenKnown(ctx, head, s, "id", []Identity{WithAge(next)}, newer)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := oneRequest(t, p, file, 70_000, 5); err != nil || !bytes.Equal(got, content[70_000:70_005]) {
		t.Errorf("%v, %v", got, err)
	}
}

// The pieces are read by code of this package; age is the one that says what is right. BenchmarkRange beside BenchmarkAge shows what the own code costs.
func BenchmarkRange(b *testing.B) {
	k := hybrid(b)
	file, s := seal(b, octets(16<<20), Options{ID: "id", Recovery: []Recipient{ToAge(k.Recipient())}})
	p := known(b, file, s, WithAge(k))
	b.SetBytes(p.Size())
	for b.Loop() {
		from, n, _ := p.Span(0, p.Size())
		r, _ := p.Range(bytes.NewReader(file[from:from+n]), 0, p.Size())
		if n, err := io.Copy(io.Discard, r); err != nil || n != p.Size() {
			b.Fatal(n, err)
		}
	}
}

func BenchmarkAge(b *testing.B) {
	k := hybrid(b)
	file, s := seal(b, octets(16<<20), Options{ID: "id", Recovery: []Recipient{ToAge(k.Recipient())}})
	b.SetBytes(s.Size)
	for b.Loop() {
		r, err := age.Decrypt(bytes.NewReader(file), k)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := io.Copy(io.Discard, r); err != nil {
			b.Fatal(err)
		}
	}
}
