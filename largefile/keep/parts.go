package keep

// The sending side of an upload in pieces (record 0093, section 4; largefile/docs/parts-design.md): when a file goes in pieces,
// where its token lies, and what is asked before Commit.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"connectrpc.com/connect"

	"atoom.id/blob/copies"
	"atoom.id/largefile"
	largefilev1alpha1 "atoom.id/largefile/gen/atoom/largefile/v1alpha1"
)

// Tokens keeps the token of an upload in pieces, so that it goes on after a restart. atoom.id/largefile/postgres keeps it in the
// reserved row of the file. A token that is lost starts a new upload, so nothing else depends on it.
type Tokens interface {
	// Token is the token of the upload of name to store; nil for none.
	Token(ctx context.Context, store, name string) ([]byte, error)
	// SetToken keeps it; nil takes it away. For a name that has no place for one it does nothing.
	SetToken(ctx context.Context, store, name string, token []byte) error
}

// UploadOption changes an [Upload].
type UploadOption func(*sending)

// Resume keeps the token of an upload to store in t, so that an upload that broke off goes on, also in another process. A file of
// two pieces or more is then sent in pieces; without it only a file that is too large for one Create is.
func Resume(t Tokens, store string) UploadOption {
	return func(s *sending) { s.tokens, s.store = t, store }
}

// PiecesRefused is the alert of a [Keeper] whose store refused an upload in pieces by a rule, as for a right that the driver
// lacks. From then on that Keeper sends a file that one Create takes by one Create; a larger file still goes in pieces and fails.
// The alert is said once for a Keeper, with no line and no file. The next Keeper tries pieces again.
const PiecesRefused copies.Kind = "uploads in pieces refused by a store"

// errOneCreate says that an upload in pieces was refused, and that the file goes by one Create from the next try on.
var errOneCreate = errors.New("keep: the upload in pieces was refused, and the next try sends the file by one Create")

// sending is how one file goes to one store.
type sending struct {
	tokens Tokens
	store  string
	// beforeCommit is asked just before the name appears by a Commit.
	beforeCommit func(context.Context) error
	// keeper is the [Keeper] that sends, which falls back to one Create; nil for [Upload].
	keeper *Keeper
	// oneCreate says that one Create of the store takes the file; [sending.inPieces] sets it.
	oneCreate bool
}

// abort tries to end an upload. Nothing depends on it: a file stays whatever it does, and what is left goes by the store's own
// rule or sweep.
func abort(ctx context.Context, client largefile.Client, name string, token []byte) {
	ctx, cancel := writing(ctx)
	defer cancel()
	_, _ = client.Abort(ctx, connect.NewRequest(&largefilev1alpha1.AbortRequest{Path: name, Token: token}))
}

// dropUpload ends the upload of name that the Keeper has a token of, if any, as far as the store lets that, and forgets it. A
// failed abort is in the driver's log.
func (k *Keeper) dropUpload(ctx context.Context, name string) {
	if token, _ := k.tokens.Token(ctx, k.o.Name, name); token != nil {
		abort(ctx, k.o.Client, name, token)
		_ = k.tokens.SetToken(ctx, k.o.Name, name, nil)
	}
}

// refusedPieces ends what there is of a refused upload, and remembers that the store refuses them.
func (k *Keeper) refusedPieces(ctx context.Context, name string, token []byte) {
	if token != nil {
		abort(ctx, k.o.Client, name, token)
		_ = k.tokens.SetToken(ctx, k.o.Name, name, nil)
	}
	if !k.noPieces.Swap(true) {
		k.o.Alert(Alert{Alert: copies.Alert{Kind: PiecesRefused, Store: k.o.Name}})
	}
}

// commitRate is the slowest that a store is taken to read a file at Commit, in bytes a second: a driver that checks the whole
// reads all of it, and no byte moves meanwhile.
const commitRate = 10 << 20

func commitTime(idle time.Duration, size int64) time.Duration {
	return idle + time.Duration(size/commitRate)*time.Second
}

// inPieces says whether the file goes to the store in pieces.
func (s *sending) inPieces(ctx context.Context, client largefile.Client, f File) (bool, error) {
	// A file without piece hashes, and one of one piece, goes by one Create, which S3 checks as a whole.
	if len(f.Pieces) < 2 {
		return false, nil
	}
	res, err := client.Capabilities(ctx, connect.NewRequest(&largefilev1alpha1.CapabilitiesRequest{}))
	if err != nil {
		return false, err
	}
	c := res.Msg
	if !c.GetResume() || f.PieceBytes <= 0 || uint64(f.PieceBytes) < c.GetMinPieceBytes() || uint64(f.PieceBytes) > c.GetMaxPieceBytes() ||
		uint64(len(f.Pieces)) > uint64(c.GetMaxPieces()) || uint64(f.Size) > c.GetMaxUploadBytes() { //nolint:gosec // sizes
		return false, nil
	}
	s.oneCreate = uint64(f.Size) <= c.GetMaxFileBytes() //nolint:gosec // a size
	if s.oneCreate && s.keeper != nil && s.keeper.noPieces.Load() {
		// An upload that broke off before pieces were given up is not gone on with.
		s.keeper.dropUpload(ctx, f.Path)
		return false, nil
	}
	return s.tokens != nil || !s.oneCreate, nil
}

// send sends the file in pieces, with the token that is kept, and keeps the one of the upload. committing is called just before
// the Commit.
func (s sending) send(ctx context.Context, client largefile.Client, f File, r io.Reader, committing func()) error {
	var token []byte
	if s.tokens != nil {
		var err error
		if token, err = s.tokens.Token(ctx, s.store, f.Path); err != nil {
			return err
		}
	}
	var used []byte
	_, err := largefile.PutPieces(ctx, client, f.Path, f.Sums, r, largefile.PiecesOptions{
		Token: token,
		Begun: func(ctx context.Context, t []byte) error {
			used = t
			if s.tokens == nil {
				return nil
			}
			return s.tokens.SetToken(ctx, s.store, f.Path, t)
		},
		BeforeCommit: func(ctx context.Context) error {
			if s.beforeCommit != nil {
				if err := s.beforeCommit(ctx); err != nil {
					return err
				}
			}
			committing()
			return nil
		},
	})
	switch {
	case largefile.Refused(err, "taken"):
		// What is left of an upload beside a file is removed; it removes no file. The answer stays taken whatever this says.
		if used == nil {
			used = token
		}
		if used != nil {
			abort(ctx, client, f.Path, used)
		}
	case largefile.Refused(err, "rule") && s.keeper != nil && s.oneCreate:
		if used == nil {
			used = token
		}
		s.keeper.refusedPieces(ctx, f.Path, used)
		return fmt.Errorf("%w: %w", errOneCreate, err)
	case largefile.Refused(err, "absent") && s.tokens != nil:
		// The store does not know the upload any more: the next try starts a new one.
		wctx, cancel := writing(ctx)
		defer cancel()
		return errors.Join(err, s.tokens.SetToken(wctx, s.store, f.Path, nil))
	}
	return err
}

// memoryTokens are those of a [Keeper]'s own uploads, of files that are recorded and have no reserved row. They are lost with the
// process, and then a file is sent again from its start.
type memoryTokens struct {
	mu sync.Mutex
	m  map[string][]byte
}

// memoryMost is how many it keeps; more than that and one of them is forgotten.
const memoryMost = 1000

func (t *memoryTokens) Token(_ context.Context, _, name string) ([]byte, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.m[name], nil
}

func (t *memoryTokens) SetToken(_ context.Context, _, name string, token []byte) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if token == nil {
		delete(t.m, name)
		return nil
	}
	if _, ok := t.m[name]; !ok && len(t.m) >= memoryMost {
		for other := range t.m {
			delete(t.m, other)
			break
		}
	}
	if t.m == nil {
		t.m = map[string][]byte{}
	}
	t.m[name] = token
	return nil
}

// sending is how the keeper sends a recorded file: in pieces where the store takes them, and before the Commit it asks the mark
// again, so that nothing gets the name while a delete may still land.
func (k *Keeper) sending() sending { return sending{tokens: &k.tokens, store: k.o.Name, keeper: k} }

// notWaiting refuses while a delete of the copy may still take effect.
func (k *Keeper) notWaiting(name string) func(context.Context) error {
	return func(ctx context.Context) error {
		_, err := k.mark(ctx, name)
		return err
	}
}

// parted is the store of a Keeper for a copy of one file that has pieces: its Create sends it in pieces where the store takes
// them.
type parted struct {
	store
	k    *Keeper
	file File
}

// Create sends the file. The copier gives such a file the long time of a Commit, so what stands still before one is ended here,
// after the idle time.
func (p parted) Create(ctx context.Context, f copies.File, r io.Reader) error {
	idle := p.k.stall()
	st := newStall(ctx, idle)
	defer st.stop()
	s := p.k.sending()
	s.beforeCommit = p.k.notWaiting(f.Name)
	ok, err := s.inPieces(st.ctx, p.c, p.file)
	switch {
	case err != nil:
		return st.why(err)
	case !ok || f.Name != p.file.Path || f.SHA256 != p.file.SHA256 || f.Size != p.file.Size:
		return st.why(p.store.Create(st.ctx, f, st.reader(r)))
	}
	err = s.send(st.ctx, p.c, p.file, st.reader(r), func() { st.timer.Reset(commitTime(idle, f.Size)) })
	// A refusal by a rule stays a failure here, and is not [copies.ErrReadOnly]: a driver that may write a file of one Create and
	// lacks a right of an upload in pieces does take files.
	if largefile.Refused(err, "taken") {
		return copies.ErrTaken
	}
	if err == nil {
		_ = p.k.tokens.SetToken(ctx, p.k.o.Name, f.Name, nil)
		return nil
	}
	return st.why(err)
}

// Open reads the copy to compare it, and ends a reading that stands still for the idle time.
func (p parted) Open(ctx context.Context, name string) (io.ReadCloser, error) {
	st := newStall(ctx, p.k.stall())
	r, err := p.store.Open(st.ctx, name)
	if err != nil {
		st.stop()
		return nil, st.why(err)
	}
	return &stalled{Reader: st.reader(r), body: r, st: st}, nil
}

// stalled is an open copy under a stall.
type stalled struct {
	io.Reader
	body io.Closer
	st   *stall
}

func (s *stalled) Close() error {
	defer s.st.stop()
	return s.body.Close()
}
