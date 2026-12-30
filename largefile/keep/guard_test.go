package keep_test

// The sending of a file in pieces by a Keeper and by Upload, one test for each guard.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"atoom.id/blob/copies"
	"atoom.id/largefile"
	"atoom.id/largefile/conformance"
	"atoom.id/largefile/keep"
)

// pieced is a shelf that takes uploads in pieces.
type pieced struct {
	*shelf

	state   sync.Mutex
	uploads map[string]map[int][]byte
	asked   []string // the token that each Begin was given
	aborted []string
	commits int
	// begin, part and commit, when set, are called first: an error is the answer.
	begin, commit func() error
	part          func(number int) error
	abort         func() error
	maxFile       int64 // of one Create, when not 0
}

func (p *pieced) MaxFileBytes() int64 {
	if p.maxFile > 0 {
		return p.maxFile
	}
	return p.shelf.MaxFileBytes()
}

func (p *pieced) PieceLimits() largefile.PieceLimits {
	return largefile.PieceLimits{Min: 1, Max: 1 << 30, Count: largefile.MaxPieces, File: 1 << 40}
}

func (p *pieced) Begin(_ context.Context, _ largefile.File, _ int64, token []byte) ([]byte, []largefile.Held, error) {
	p.state.Lock()
	defer p.state.Unlock()
	p.asked = append(p.asked, string(token))
	if p.begin != nil {
		if err := p.begin(); err != nil {
			return nil, nil, err
		}
	}
	if parts, ok := p.uploads[string(token)]; ok {
		var held []largefile.Held
		for n := 1; n <= len(parts); n++ {
			if b, ok := parts[n]; ok {
				held = append(held, largefile.Held{Number: n, SHA256: sha256.Sum256(b)})
			}
		}
		return token, held, nil
	}
	next := "u" + strconv.Itoa(len(p.asked))
	p.uploads[next] = map[int][]byte{}
	return []byte(next), nil, nil
}

func (p *pieced) Part(_ context.Context, _ string, token []byte, number int, _ int64, _ [32]byte, body io.Reader) error {
	b, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	p.state.Lock()
	defer p.state.Unlock()
	if p.part != nil {
		if err := p.part(number); err != nil {
			return err
		}
	}
	p.uploads[string(token)][number] = b
	return nil
}

func (p *pieced) Commit(_ context.Context, path string, token []byte, pieces [][32]byte) (bool, error) {
	p.state.Lock()
	defer p.state.Unlock()
	p.commits++
	if p.commit != nil {
		if err := p.commit(); err != nil {
			return false, err
		}
	}
	var whole []byte
	for n := range pieces {
		whole = append(whole, p.uploads[string(token)][n+1]...)
	}
	if _, ok := p.get(path); ok {
		return false, largefile.ErrTaken
	}
	p.set(path, whole)
	delete(p.uploads, string(token))
	return true, nil
}

func (p *pieced) Abort(_ context.Context, _ string, token []byte) error {
	p.state.Lock()
	defer p.state.Unlock()
	p.aborted = append(p.aborted, string(token))
	if p.abort != nil {
		if err := p.abort(); err != nil {
			return err
		}
	}
	delete(p.uploads, string(token))
	return nil
}

// inPieces is a world whose store a takes pieces, with the file f of those bytes and that piece size recorded.
func inPieces(t *testing.T, bytesOfF []byte, pieceBytes int64) (*world, *pieced, keep.File, func(*keep.KeeperOptions)) {
	t.Helper()
	w := newWorld(t)
	p := &pieced{shelf: w.shelves["a"], uploads: map[string]map[int][]byte{}}
	c, stop := conformance.InProcess(largefile.NewHandler(p, largefile.Options{}))
	t.Cleanup(stop)
	h := largefile.NewHasher(pieceBytes)
	_, _ = h.Write(bytesOfF)
	f := keep.File{Path: "f", Sums: h.Sum()}
	w.files.record(f, "a", "b", "c")
	return w, p, f, func(o *keep.KeeperOptions) { o.Client = c }
}

func TestReplaceStartsANewUploadAfterItsDelete(t *testing.T) {
	w, p, _, pieces := inPieces(t, data("f"), 4)
	w.missing("f")
	k := w.keeper(pieces)
	p.part = func(n int) error {
		if n == 2 {
			return errBroken
		}
		return nil
	}
	if err := replace(k, "f"); err == nil {
		t.Fatal("the upload did not break")
	}
	p.part = nil
	p.set("f", []byte("rot"))
	if err := replace(k, "f"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(p.asked, []string{"", ""}) {
		t.Errorf("Begin was given %q", p.asked)
	}
	if !slices.Equal(p.aborted, []string{"u1"}) {
		t.Errorf("the old upload was not ended: aborted %q", p.aborted)
	}
	w.isRight("f")
}

func TestReplaceForgetsTheTokenOfAnUploadThatEnded(t *testing.T) {
	w, p, _, pieces := inPieces(t, data("f"), 4)
	w.missing("f")
	k := w.keeper(pieces)
	for range 2 {
		if err := replace(k, "f"); err != nil {
			t.Fatal(err)
		}
		w.missing("f")
	}
	if !slices.Equal(p.asked, []string{"", ""}) {
		t.Errorf("Begin was given %q", p.asked)
	}
}

// Copy too forgets the token of an upload that ended.
func TestCopyForgetsTheTokenOfAnUploadThatEnded(t *testing.T) {
	w, p, _, pieces := inPieces(t, data("f"), 4)
	w.shelves["b"].set("f", data("f"))
	w.files.set("b", "f", copies.Mark{Name: "f", Put: w.now()})
	k := w.keeper(pieces)
	if err := k.Copy(ctx); err != nil {
		t.Fatal(err)
	}
	w.missing("f")
	if err := replace(k, "f"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(p.asked, []string{"", ""}) {
		t.Errorf("Begin was given %q", p.asked)
	}
}

// Copy asks the mark again before the Commit: a delete that may still land holds it back.
func TestCopyAsksTheMarkBeforeItsCommit(t *testing.T) {
	w, p, _, pieces := inPieces(t, data("f"), 4)
	w.shelves["b"].set("f", data("f"))
	w.files.set("b", "f", copies.Mark{Name: "f", Put: w.now()})
	p.part = func(int) error {
		w.files.aDeleteTravels("a", "f")
		return nil
	}
	err := w.keeper(pieces).Copy(ctx)
	if _, there := p.get("f"); there || p.commits != 0 {
		t.Errorf("the name was given during a delete: %d commits, %v", p.commits, err)
	}
}

// A right that the driver lacks is a failure of the copy, and does not say that the store takes no file.
func TestARefusedUploadIsNotAStoreThatIsOnlyRead(t *testing.T) {
	w, p, _, pieces := inPieces(t, data("f"), 4)
	w.shelves["b"].set("f", data("f"))
	w.files.set("b", "f", copies.Mark{Name: "f", Put: w.now()})
	p.begin = func() error { return largefile.ErrDenied }
	err := w.keeper(pieces).Copy(ctx)
	if !largefile.Refused(err, "rule") || errors.Is(err, copies.ErrReadOnly) {
		t.Errorf("copy: %v", err)
	}
}

type tokens map[string]string

func (m tokens) Token(_ context.Context, _, name string) ([]byte, error) {
	if m[name] == "" {
		return nil, nil
	}
	return []byte(m[name]), nil
}

func (m tokens) SetToken(_ context.Context, _, name string, token []byte) error {
	if token == nil {
		delete(m, name)
		return nil
	}
	m[name] = string(token)
	return nil
}

func TestTheTokenAfterARefusedCommit(t *testing.T) {
	for name, c := range map[string]struct {
		answer  error
		token   string
		aborted []string
	}{
		"the upload is gone": {largefile.ErrNoUpload, "", nil},
		"the name is taken":  {largefile.ErrTaken, "u1", []string{"u1"}},
		"a failure":          {errBroken, "u1", nil},
	} {
		t.Run(name, func(t *testing.T) {
			_, p, f, pieces := inPieces(t, data("f"), 4)
			var o keep.KeeperOptions
			pieces(&o)
			p.commit = func() error {
				if errors.Is(c.answer, largefile.ErrTaken) {
					p.set("f", []byte("other"))
				}
				return c.answer
			}
			kept := tokens{}
			if err := keep.Upload(ctx, o.Client, f, opens(data("f")), keep.Resume(kept, "a")); err == nil {
				t.Fatal("the upload ended well")
			}
			if kept["f"] != c.token || !slices.Equal(p.aborted, c.aborted) {
				t.Errorf("the token is %q, aborted %q", kept["f"], p.aborted)
			}
		})
	}
}

// At a Commit a driver may read the whole file, so it has longer than the idle time: in Copy and in Replace.
func TestACommitHasTheTimeToReadTheFile(t *testing.T) {
	big := bytes.Repeat([]byte("0123456789abcdef"), 11<<16) // 11 MiB: a second more than the idle time
	for name, run := range map[string]func(*world, *keep.Keeper) error{
		"copy": func(w *world, k *keep.Keeper) error {
			w.shelves["b"].set("f", big)
			w.files.set("b", "f", copies.Mark{Name: "f", Put: w.now()})
			return k.Copy(ctx)
		},
		"replace": func(w *world, k *keep.Keeper) error {
			w.missing("f")
			return k.Replace(ctx, "f", opens(big))
		},
	} {
		t.Run(name, func(t *testing.T) {
			w, p, _, pieces := inPieces(t, big, 4<<20)
			p.commit = func() error {
				time.Sleep(900 * time.Millisecond)
				return nil
			}
			err := run(w, w.keeper(pieces, func(o *keep.KeeperOptions) { o.Idle = 500 * time.Millisecond }))
			if got, _ := p.get("f"); err != nil || !bytes.Equal(got, big) {
				t.Errorf("%d bytes: %v", len(got), err)
			}
		})
	}
}
