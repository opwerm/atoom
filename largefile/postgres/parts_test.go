//go:build unix

package postgres_test

// Uploads in pieces (record 0093, section 4): the token in the reserved row, and the Keeper's Replace in pieces.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"slices"
	"strconv"
	"testing"
	"testing/iotest"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"

	"atoom.id/blob/copies"
	"atoom.id/largefile"
	largefilev1alpha1 "atoom.id/largefile/gen/atoom/largefile/v1alpha1"
	"atoom.id/largefile/keep"
)

// upload is one upload in pieces of the shop, by its token.
type upload struct {
	file   largefile.File
	piece  int64
	pieces map[int][]byte
}

func (s *shop) PieceLimits() largefile.PieceLimits {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.inPieces {
		return largefile.PieceLimits{}
	}
	return largefile.PieceLimits{Min: 1, Max: 1 << 20, Count: 10000, File: 1 << 30}
}

func (s *shop) Begin(_ context.Context, f largefile.File, pieceBytes int64, token []byte) ([]byte, []largefile.Held, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.files[f.Path]; ok {
		return nil, nil, largefile.ErrTaken
	}
	u := s.uploads[string(token)]
	if u == nil || u.file != f || u.piece != pieceBytes {
		s.ops["begin"]++
		token = []byte("upload " + strconv.Itoa(s.ops["begin"]))
		u = &upload{file: f, piece: pieceBytes, pieces: map[int][]byte{}}
		if s.uploads == nil {
			s.uploads = map[string]*upload{}
		}
		s.uploads[string(token)] = u
	}
	var held []largefile.Held
	for n, b := range u.pieces {
		held = append(held, largefile.Held{Number: n, SHA256: sha256.Sum256(b)})
	}
	slices.SortFunc(held, func(a, b largefile.Held) int { return a.Number - b.Number })
	return token, held, nil
}

func (s *shop) Part(_ context.Context, path string, token []byte, number int, _ int64, _ [32]byte, body io.Reader) error {
	b, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.uploads[string(token)]
	if u == nil || u.file.Path != path {
		return largefile.ErrNoUpload
	}
	u.pieces[number] = b
	s.ops["part"]++
	return nil
}

func (s *shop) Commit(_ context.Context, path string, token []byte, pieces [][32]byte) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.uploads[string(token)]
	if u == nil || u.file.Path != path {
		return false, largefile.ErrNoUpload
	}
	var all []byte
	for i, sum := range pieces {
		b, ok := u.pieces[i+1]
		if !ok || sha256.Sum256(b) != sum {
			return false, largefile.ErrDigest
		}
		all = append(all, b...)
	}
	if int64(len(all)) != u.file.Size || sha256.Sum256(all) != u.file.SHA256 {
		return false, largefile.ErrDigest
	}
	if _, ok := s.files[path]; ok {
		return false, largefile.ErrTaken
	}
	if s.pending[path] > 0 {
		s.broken = append(s.broken, "a commit of "+path+" while a delete may land")
	}
	s.files[path], s.wrong[path] = all, 0
	delete(s.uploads, string(token))
	s.ops["commit"]++
	return true, nil
}

func (s *shop) Abort(_ context.Context, path string, token []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if u := s.uploads[string(token)]; u != nil && u.file.Path == path {
		delete(s.uploads, string(token))
	}
	return nil
}

func (s *shop) open() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.uploads)
}

// hookedClient calls at before and after the calls of an upload in pieces that one client can see.
type hookedClient struct {
	largefile.Client
	at func(point string)
}

func (c hookedClient) Commit(ctx context.Context, req *connect.Request[largefilev1alpha1.CommitRequest]) (*connect.Response[largefilev1alpha1.CommitResponse], error) {
	c.at("before Commit")
	res, err := c.Client.Commit(ctx, req)
	c.at("after Commit")
	return res, err
}

type hookedTokens struct {
	keep.Tokens
	at func(point string)
}

func (h hookedTokens) SetToken(ctx context.Context, store, name string, token []byte) error {
	h.at("before SetToken")
	err := h.Tokens.SetToken(ctx, store, name, token)
	h.at("after SetToken")
	return err
}

// atByte calls then when the byte at is asked for, and reads byte by byte, so that nothing is read ahead.
type atByte struct {
	r    io.Reader
	n    int
	at   int
	then func()
}

func (a *atByte) Read(p []byte) (int, error) {
	if a.n == a.at {
		a.then()
	}
	n, err := a.r.Read(p)
	a.n += n
	return n, err
}

// The first upload of a file, by a process that is killed at each step: the next one goes on with the token in the reserved row,
// sends only what the store does not hold, and ends with one file, a record and no token.
func TestAnUploadInPiecesKilledAtEachStep(t *testing.T) {
	const name = "a"
	ctx := context.Background()
	rec := recordOf(name)
	upload := func(client largefile.Client, tokens keep.Tokens, open func() (io.ReadCloser, error)) error {
		return keep.Upload(ctx, client, rec, open, keep.Resume(tokens, "vault"))
	}
	if point := os.Getenv(envPoint); point != "" {
		h := childHall(t)
		at := func(p string) {
			if p == point {
				kill()
			}
		}
		if err := h.s.inTx(func(tx pgx.Tx) error { return h.s.Reserve(ctx, tx, rec) }); err != nil {
			t.Fatal(err)
		}
		at("reserved")
		open := opens(name)
		if n, err := strconv.Atoi(point); err == nil {
			open = func() (io.ReadCloser, error) {
				r := iotest.OneByteReader(bytes.NewReader(bytesOf(name)))
				return io.NopCloser(&atByte{r: r, at: n, then: kill}), nil
			}
		}
		if err := upload(hookedClient{h.clients["vault"], at}, hookedTokens{h.s, at}, open); err != nil {
			t.Fatal(err)
		}
		at("uploaded")
		t.Fatal(h.s.inTx(func(tx pgx.Tx) error { return h.s.Record(ctx, tx, "vault", rec) }))
	}
	pieces := len(rec.Pieces)
	for _, c := range []struct {
		step, point   string
		token         bool // the row has one after the kill
		begins, parts int  // of the whole case
	}{
		{step: "after the name is reserved", point: "reserved", begins: 1, parts: pieces},
		{step: "after Begin, the token not kept", point: "before SetToken", begins: 2, parts: pieces},
		{step: "after the token is kept", point: "after SetToken", token: true, begins: 1, parts: pieces},
		// The byte after two pieces is asked for when both are sent.
		{step: "after two pieces", point: "9", token: true, begins: 1, parts: pieces},
		{step: "before Commit", point: "before Commit", token: true, begins: 1, parts: pieces},
		{step: "after Commit", point: "after Commit", token: true, begins: 1, parts: pieces},
		{step: "after the upload, before the record", point: "uploaded", token: true, begins: 1, parts: pieces},
	} {
		t.Run(c.step, func(t *testing.T) {
			h := newHall(t)
			vault := h.shops["vault"]
			vault.faults(func() { vault.inPieces = true })
			h.killedAt(t, c.point)
			if token, err := h.s.Token(ctx, "vault", name); err != nil || (token != nil) != c.token {
				t.Fatalf("the token in the row: %q, %v", token, err)
			}
			if token, err := h.s.Token(ctx, "house", name); err != nil || token != nil {
				t.Fatalf("a token for another store: %q, %v", token, err)
			}
			// Another store does not take the token away.
			if err := h.s.SetToken(ctx, "house", name, nil); err != nil {
				t.Fatal(err)
			}
			if token, err := h.s.Token(ctx, "vault", name); err != nil || (token != nil) != c.token {
				t.Fatalf("the token after another store took its own away: %q, %v", token, err)
			}
			if err := upload(h.clients["vault"], h.s, opens(name)); err != nil {
				t.Fatal(err)
			}
			if err := h.s.inTx(func(tx pgx.Tx) error { return h.s.Record(ctx, tx, "vault", rec) }); err != nil {
				t.Fatal(err)
			}
			h.isRight(t, name)
			if token, err := h.s.Token(ctx, "vault", name); err != nil || token != nil {
				t.Errorf("the token after the record: %q, %v", token, err)
			}
			if n := scalar[int](t, h.s, `SELECT count(*) FROM $s.files WHERE upload_token IS NOT NULL`); n != 0 {
				t.Errorf("%d rows keep a token", n)
			}
			if got := []int{vault.count("begin"), vault.count("part"), vault.count("commit"), vault.count("create")}; !slices.Equal(got, []int{c.begins, c.parts, 1, 0}) {
				t.Errorf("begin, part, commit, create: %v, want %v", got, []int{c.begins, c.parts, 1, 0})
			}
			// An upload whose token was never kept stays; a store removes it by age.
			if n := vault.open(); n != c.begins-1 {
				t.Errorf("%d uploads are open, want %d", n, c.begins-1)
			}
		})
	}
}

// Copy and Replace of a file of several pieces go in pieces.
func TestReplaceInPieces(t *testing.T) {
	t.Run("copy", func(t *testing.T) {
		h := newHall(t)
		h.add(t, "a")
		h.lose(t, "a")
		h.s.put(t, "vault", "a", copies.Mark{})
		vault := h.shops["vault"]
		vault.faults(func() { vault.inPieces = true })
		if err := h.keeper(t, "vault").Copy(context.Background()); err != nil {
			t.Fatal(err)
		}
		h.isRight(t, "a")
		if got := []int{vault.count("commit"), vault.count("create")}; !slices.Equal(got, []int{1, 0}) {
			t.Errorf("commit, create: %v", got)
		}
	})
	h := newHall(t)
	h.add(t, "a")
	h.rot(t, "a")
	vault := h.shops["vault"]
	vault.faults(func() { vault.inPieces = true })
	replace(t, h.keeper(t, "vault"), "a")
	h.isRight(t, "a")
	if got := []int{vault.count("commit"), vault.count("create")}; !slices.Equal(got, []int{1, 0}) {
		t.Errorf("commit, create: %v", got)
	}
}

// While the pieces of a Replace are sent, a delete of the copy is permitted and has no answer: nothing is committed.
func TestNoCommitWhileADeleteMayLand(t *testing.T) {
	ctx := context.Background()
	h := newHall(t)
	h.add(t, "a")
	h.rot(t, "a")
	vault := h.shops["vault"]
	vault.faults(func() { vault.inPieces = true })
	permit := func() {
		h.s.put(t, "vault", "a", bad())
		ok, err := h.s.Permit(ctx, "vault", "a", h.s.mark(t, "vault", "a").Rev, [16]byte{1})
		if err != nil || !ok {
			t.Errorf("Permit: %v, %v", ok, err)
		}
	}
	k := h.keeper(t, "vault")
	open := func() (io.ReadCloser, error) {
		return io.NopCloser(&atByte{r: iotest.OneByteReader(bytes.NewReader(bytesOf("a"))), at: 9, then: permit}), nil
	}
	// The first reader is that of the check of the new bytes.
	opened := 0
	err := k.Replace(ctx, "a", func() (io.ReadCloser, error) {
		if opened++; opened == 1 {
			return opens("a")()
		}
		return open()
	})
	var wait *keep.WaitError
	if !errors.As(err, &wait) {
		t.Fatalf("a delete may land: %v", err)
	}
	if n := vault.count("commit"); n != 0 {
		t.Fatalf("%d commits while the delete may land", n)
	}
	replace(t, k, "a")
	h.isRight(t, "a")
	if n := vault.count("part"); n != len(recordOf("a").Pieces) {
		t.Errorf("%d pieces sent, want each once", n)
	}
}
