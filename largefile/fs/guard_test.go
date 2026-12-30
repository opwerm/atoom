package fs_test

// What an upload in pieces must not do, one test for each guard.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/largefile"
	"atoom.id/largefile/conformance"
	"atoom.id/largefile/fs"
	largefilev1alpha1 "atoom.id/largefile/gen/atoom/largefile/v1alpha1"
)

func quiet(t *testing.T, root string) (*fs.Driver, largefile.Client) {
	t.Helper()
	return open(t, fs.Options{Root: root, Logger: slog.New(slog.DiscardHandler)})
}

func commitAt(c largefile.Client, path string, token []byte, s largefile.Sums) error {
	var list [][]byte
	for i := range s.Pieces {
		list = append(list, s.Pieces[i][:])
	}
	_, err := c.Commit(context.Background(), connect.NewRequest(&largefilev1alpha1.CommitRequest{Path: path, Token: token, Pieces: list}))
	return err
}

func pieceOf(data []byte, n int) []byte {
	return data[(n-1)*fs.MinPieceBytes : min(n*fs.MinPieceBytes, len(data))]
}

func sendAll(t *testing.T, c largefile.Client, path string, token, data []byte) {
	t.Helper()
	for n := 1; n <= 3; n++ {
		if err := sendPart(c, path, token, n, pieceOf(data, n)); err != nil {
			t.Fatal(err)
		}
	}
}

// makeOld sets the time of every file of an upload two hours back.
func makeOld(t *testing.T, root string) {
	t.Helper()
	old := time.Now().Add(-2 * time.Hour)
	for _, n := range regular(t, root) {
		if strings.HasPrefix(filepath.Base(n), ".up-") {
			if err := os.Chtimes(filepath.Join(root, n), old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// A token is of one path, also beside another in the same directory.
func TestATokenNamesNoUploadOfAnotherPath(t *testing.T) {
	data, s := parted()
	root := rootDir(t)
	_, c := quiet(t, root)
	token, _ := begin(t, c, "d/a", s, nil)
	if err := sendPart(c, "d/b", token, 1, pieceOf(data, 1)); !largefile.Refused(err, "absent") {
		t.Errorf("a part under another name: %v", err)
	}
	sendAll(t, c, "d/a", token, data)
	if err := commitAt(c, "d/b", token, s); !largefile.Refused(err, "absent") {
		t.Errorf("a commit under another name: %v", err)
	}
	abort(t, c, "d/b", token)
	if other, _ := begin(t, c, "d/b", s, token); bytes.Equal(other, token) {
		t.Error("another name goes on with the upload")
	}
	if err := commitAt(c, "d/a", token, s); err != nil {
		t.Fatalf("the upload of the token: %v", err)
	}
	holds(t, root, "d/a", data)
}

// After a crash between the link and the removal of the upload, the token gives no second name to the file.
func TestATokenGivesAFileNoSecondName(t *testing.T) {
	data, s := parted()
	root := rootDir(t)
	client, wait := driverProcess(t, root, "commit: linked")
	var token []byte
	_ = send(client, "d/a", data, s, &token)
	_ = wait()
	_, c := quiet(t, root)
	if err := commitAt(c, "d/b", token, s); !largefile.Refused(err, "absent") {
		t.Errorf("a commit under another name: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "d/b")); !os.IsNotExist(err) {
		t.Errorf("another name was given: %v", err)
	}
}

// A host that bounds its files and says nothing of uploads in pieces bounds both.
func TestMaxFileBytesBoundsAnUploadToo(t *testing.T) {
	_, s := parted()
	for name, c := range map[string]struct {
		o    fs.Options
		want uint64
	}{
		"one bound":   {fs.Options{MaxFileBytes: 1 << 20}, 1 << 20},
		"both bounds": {fs.Options{MaxFileBytes: 1 << 20, MaxUploadBytes: 1 << 30}, 1 << 30},
		"none":        {fs.Options{}, fs.DefaultMaxUploadBytes},
	} {
		o := c.o
		o.Root, o.Logger = rootDir(t), slog.New(slog.DiscardHandler)
		_, client := open(t, o)
		res, err := client.Capabilities(context.Background(), connect.NewRequest(&largefilev1alpha1.CapabilitiesRequest{}))
		if err != nil || res.Msg.GetMaxUploadBytes() != c.want {
			t.Errorf("%s: %d, want %d: %v", name, res.Msg.GetMaxUploadBytes(), c.want, err)
		}
		var token []byte
		if err := send(client, "a", make([]byte, s.Size), s, &token); name == "one bound" && !largefile.Refused(err, "bound") {
			t.Errorf("%s: a file over the bound in pieces: %v", name, err)
		}
	}
}

// An upload that was just resumed is young again, also before it wrote anything.
func TestAResumedUploadIsNotSwept(t *testing.T) {
	data, s := parted()
	root := rootDir(t)
	d, c := quiet(t, root)
	token, _ := begin(t, c, "a", s, nil)
	if err := sendPart(c, "a", token, 1, pieceOf(data, 1)); err != nil {
		t.Fatal(err)
	}
	makeOld(t, root)
	begin(t, c, "a", s, token)
	if n, err := d.Sweep(context.Background(), time.Hour); err != nil || n != 0 {
		t.Errorf("Sweep removed %d after a resume: %v", n, err)
	}
}

// A root that is gone, as of a disk that is not mounted, says nothing of an upload: the sender keeps its token.
func TestALostRootSaysNothingOfAnUpload(t *testing.T) {
	data, s := parted()
	root := rootDir(t)
	_, c := quiet(t, root)
	token, _ := begin(t, c, "a", s, nil)
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	_, aerr := c.Abort(context.Background(), connect.NewRequest(&largefilev1alpha1.AbortRequest{Path: "a", Token: token}))
	for call, err := range map[string]error{
		"part": sendPart(c, "a", token, 1, pieceOf(data, 1)), "commit": commitAt(c, "a", token, s), "abort": aerr,
	} {
		if !largefile.Refused(err, "engine") {
			t.Errorf("%s: %v", call, err)
		}
	}
}

// The name of an upload that is left beside its file, after a crash, does not keep the file from being deleted.
func TestDeleteRemovesTheLeftoverNameOfItsUpload(t *testing.T) {
	data, s := parted()
	root := rootDir(t)
	client, wait := driverProcess(t, root, "commit: linked")
	var token []byte
	_ = send(client, "d/a", data, s, &token)
	_ = wait()
	d, _ := quiet(t, root)
	if err := d.Delete(context.Background(), "d/a"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if names := regular(t, root); len(names) != 0 {
		t.Errorf("left: %v", names)
	}
}

// The delete of a file that a crash left beside the name of its upload takes that name only: another upload in the directory
// stays.
func TestDeleteTakesOnlyItsOwnLeftover(t *testing.T) {
	data, s := parted()
	root := rootDir(t)
	client, wait := driverProcess(t, root, "commit: linked")
	var token []byte
	_ = send(client, "d/a", data, s, &token)
	_ = wait()
	d, c := quiet(t, root)
	other, _ := begin(t, c, "d/b", s, nil)
	sendAll(t, c, "d/b", other, data)
	if err := d.Delete(context.Background(), "d/a"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if names := regular(t, root); len(names) != 2 {
		t.Errorf("left: %v", names)
	}
	if err := commitAt(c, "d/b", other, s); err != nil {
		t.Errorf("the other upload: %v", err)
	}
}

// Sweep goes on past a directory that it may not read, and says so.
func TestSweepGoesOnPastADirectory(t *testing.T) {
	_, s := parted()
	root := rootDir(t)
	d, c := quiet(t, root)
	begin(t, c, "z/a", s, nil)
	makeOld(t, root)
	closed := filepath.Join(root, "lost+found")
	if err := os.Mkdir(closed, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(closed, 0o700) }) //nolint:gosec // the test's own directory
	if n, err := d.Sweep(context.Background(), time.Hour); n != 1 || !errors.Is(err, os.ErrPermission) {
		t.Errorf("Sweep removed %d, %v", n, err)
	}
}

// A state that cannot be opened for writing cannot be locked everywhere: the upload stays and the host is told.
func TestSweepTellsOfAStateItCannotLock(t *testing.T) {
	_, s := parted()
	root := rootDir(t)
	d, c := quiet(t, root)
	begin(t, c, "a", s, nil)
	_, state := uploadFiles(t, root)
	if err := os.Chmod(state, 0o400); err != nil {
		t.Fatal(err)
	}
	makeOld(t, root)
	if n, err := d.Sweep(context.Background(), time.Hour); n != 0 || !errors.Is(err, os.ErrPermission) {
		t.Errorf("Sweep removed %d, %v", n, err)
	}
	uploadFiles(t, root)
}

// A Begin that fails leaves no file that nobody has the token of.
func TestBeginThatFailsLeavesNothing(t *testing.T) {
	_, s := parted()
	root := rootDir(t)
	d, c := quiet(t, root)
	fs.SetStep(d, func(step string) {
		if step == "begin: made the state" {
			_ = os.Chmod(root, 0o300) //nolint:gosec // the sync of the directories cannot open it
		}
	})
	_, err := c.Begin(context.Background(), connect.NewRequest(&largefilev1alpha1.BeginRequest{
		Path: "d/a", Size: uint64(s.Size), Sha256: s.SHA256[:], PieceBytes: uint64(s.PieceBytes), //nolint:gosec // sizes
	}))
	if err := os.Chmod(root, 0o750); err != nil { //nolint:gosec // as it was
		t.Fatal(err)
	}
	if !largefile.Refused(err, "engine") {
		t.Fatalf("begin: %v", err)
	}
	if names := regular(t, root); len(names) != 0 {
		t.Errorf("left: %v", names)
	}
}

// At the most records that a state holds, Part refuses, and what is held stays held.
func TestAStateAtItsLimitTakesNoMorePieces(t *testing.T) {
	data, s := parted()
	root := rootDir(t)
	_, c := quiet(t, root)
	token, _ := begin(t, c, "a", s, nil)
	_, state := uploadFiles(t, root)
	b, err := os.ReadFile(state) //nolint:gosec // the test's own directory
	if err != nil {
		t.Fatal(err)
	}
	header := len(b)
	if err := sendPart(c, "a", token, 1, pieceOf(data, 1)); err != nil {
		t.Fatal(err)
	}
	if b, err = os.ReadFile(state); err != nil { //nolint:gosec // the test's own directory
		t.Fatal(err)
	}
	f, err := os.OpenFile(state, os.O_WRONLY|os.O_APPEND, 0) //nolint:gosec // the test's own directory
	if err != nil {
		t.Fatal(err)
	}
	_, werr := f.Write(bytes.Repeat(b[header:], 4*largefile.MaxPieces-1))
	if err := errors.Join(werr, f.Close()); err != nil {
		t.Fatal(err)
	}
	if err := sendPart(c, "a", token, 2, pieceOf(data, 2)); !largefile.Refused(err, "rule") {
		t.Errorf("a new piece: %v", err)
	}
	if err := sendPart(c, "a", token, 1, bytes.Repeat([]byte{7}, fs.MinPieceBytes)); !largefile.Refused(err, "rule") {
		t.Errorf("other bytes for a held piece: %v", err)
	}
	if err := sendPart(c, "a", token, 1, pieceOf(data, 1)); err != nil {
		t.Errorf("a held piece again: %v", err)
	}
	// Begin does not go on with it: it takes no other bytes any more, so a new upload takes its place.
	next, held := begin(t, c, "a", s, token)
	if bytes.Equal(next, token) || len(held) != 0 {
		t.Errorf("Begin went on with the full upload: held %v", held)
	}
	if names := regular(t, root); len(names) != 2 {
		t.Errorf("the files: %v", names)
	}
	sendAll(t, c, "a", next, data)
}

// A state is read past what Part writes: Commit takes back a piece that reads wrong, and that record counts too.
func TestAPieceTakenBackFromAFullStateIsNotHeld(t *testing.T) {
	data, s := parted()
	root := rootDir(t)
	_, c := quiet(t, root)
	token, _ := begin(t, c, "a", s, nil)
	file, state := uploadFiles(t, root)
	read := func() []byte {
		b, err := os.ReadFile(state) //nolint:gosec // the test's own directory
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	header := len(read())
	sendAll(t, c, "a", token, data)
	b := read()
	record := b[header : header+(len(b)-header)/3] // that of the first piece
	full := append(slices.Clone(b), bytes.Repeat(record, 4*largefile.MaxPieces-3)...)
	if err := os.WriteFile(state, full, 0o600); err != nil {
		t.Fatal(err)
	}
	damage := func(to byte) {
		f, err := os.OpenFile(file, os.O_WRONLY, 0) //nolint:gosec // the test's own directory
		if err != nil {
			t.Fatal(err)
		}
		_, werr := f.WriteAt([]byte{to}, 0)
		if err := errors.Join(werr, f.Close()); err != nil {
			t.Fatal(err)
		}
	}
	damage(data[0] ^ 1)
	if err := commitAt(c, "a", token, s); !largefile.Refused(err, "digest") {
		t.Fatalf("commit of a damaged piece: %v", err)
	}
	damage(data[0])
	if err := commitAt(c, "a", token, s); !largefile.Refused(err, "digest") {
		t.Errorf("a piece that was taken back is held: %v", err)
	}
}

// An upload that was removed between its loading and the renewal of its time is not gone on with.
func TestAnUploadRemovedBeforeItIsRenewedStartsAnew(t *testing.T) {
	data, s := parted()
	root := rootDir(t)
	d, c := quiet(t, root)
	token, _ := begin(t, c, "a", s, nil)
	if err := sendPart(c, "a", token, 1, pieceOf(data, 1)); err != nil {
		t.Fatal(err)
	}
	file, state := uploadFiles(t, root)
	fs.SetStep(d, func(step string) {
		if step == "begin: loaded" {
			_ = os.Remove(state)
		}
	})
	next, held := begin(t, c, "a", s, token)
	if bytes.Equal(next, token) || len(held) != 0 {
		t.Errorf("Begin went on with a removed upload: held %v", held)
	}
	_ = os.Remove(file)
}

// A delete that another one overtakes, between the removal of an upload's name and the second look, says that there is no file.
func TestADeleteOvertakenByAnotherSaysAbsent(t *testing.T) {
	root := rootDir(t)
	d, c := quiet(t, root)
	if err := put(c, "a", "x"); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(root, "a"), filepath.Join(root, ".up-"+strings.Repeat("0", 32))); err != nil {
		t.Fatal(err)
	}
	fs.SetStep(d, func(step string) {
		if step == "delete: looked for the upload's name" {
			_ = os.Remove(filepath.Join(root, "a"))
		}
	})
	if err := d.Delete(context.Background(), "a"); !errors.Is(err, largefile.ErrAbsent) {
		t.Errorf("delete: %v", err)
	}
}

// Commit holds the whole file against its SHA-256, also when every piece is as it was said.
func TestCommitChecksTheWholeFile(t *testing.T) {
	data, s := parted()
	s.SHA256 = sha256.Sum256([]byte("another file"))
	root := rootDir(t)
	_, c := quiet(t, root)
	token, _ := begin(t, c, "a", s, nil)
	sendAll(t, c, "a", token, data)
	if err := commitAt(c, "a", token, s); !largefile.Refused(err, "digest") {
		t.Errorf("commit: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "a")); !os.IsNotExist(err) {
		t.Errorf("the name was given: %v", err)
	}
}

// An upload that was removed between the opening of its state and the lock is no upload.
func TestAnUploadRemovedBeforeItsLockIsGone(t *testing.T) {
	data, s := parted()
	root := rootDir(t)
	d, c := quiet(t, root)
	token, _ := begin(t, c, "a", s, nil)
	_, state := uploadFiles(t, root)
	fs.SetStep(d, func(step string) {
		if step == "load: opened" {
			_ = os.Remove(state)
		}
	})
	if err := sendPart(c, "a", token, 1, pieceOf(data, 1)); !largefile.Refused(err, "absent") {
		t.Errorf("part: %v", err)
	}
}

// The sender sends again a piece that the store holds with another hash than its own.
func TestAHeldPieceWithAnotherHashIsSentAgain(t *testing.T) {
	data, s := parted()
	root := rootDir(t)
	_, c := quiet(t, root)
	token, _ := begin(t, c, "a", s, nil)
	if err := sendPart(c, "a", token, 1, bytes.Repeat([]byte{7}, fs.MinPieceBytes)); err != nil {
		t.Fatal(err)
	}
	if err := send(c, "a", data, s, &token); err != nil {
		t.Fatal(err)
	}
	holds(t, root, "a", data)
}

// Abort does not remove an upload that a call works on.
func TestAbortWaitsForAPart(t *testing.T) {
	data, s := parted()
	root := rootDir(t)
	d, c := quiet(t, root)
	token, _ := begin(t, c, "a", s, nil)
	other, stop := conformance.InProcess(d.Handler())
	t.Cleanup(stop)
	var second error
	fs.SetStep(d, func(step string) {
		if step == "part: before the write" {
			_, second = other.Abort(context.Background(), connect.NewRequest(&largefilev1alpha1.AbortRequest{Path: "a", Token: token}))
		}
	})
	if err := sendPart(c, "a", token, 1, pieceOf(data, 1)); err != nil {
		t.Fatal(err)
	}
	if !largefile.Refused(second, "engine") {
		t.Errorf("abort during a part: %v", second)
	}
	uploadFiles(t, root)
}

// A piece that stops arriving is ended after the idle time, and gives back its upload.
func TestAPieceThatStallsIsEnded(t *testing.T) {
	data, s := parted()
	root := rootDir(t)
	d, c := open(t, fs.Options{Root: root, Limits: largefile.Limits{UploadIdle: 300 * time.Millisecond}, Logger: slog.New(slog.DiscardHandler)})
	token, _ := begin(t, c, "a", s, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stalled := c.Part(ctx)
	for _, m := range []*largefilev1alpha1.PartRequest{
		{Content: &largefilev1alpha1.PartRequest_Header{Header: &largefilev1alpha1.PartHeader{
			Path: "a", Token: token, Number: 1, Size: fs.MinPieceBytes, Sha256: s.Pieces[0][:],
		}}},
		{Content: &largefilev1alpha1.PartRequest_Chunk{Chunk: data[:10]}},
	} {
		if err := stalled.Send(m); err != nil {
			t.Fatal(err)
		}
	}
	other, stop := conformance.InProcess(d.Handler())
	t.Cleanup(stop)
	time.Sleep(100 * time.Millisecond)
	if err := sendPart(other, "a", token, 2, pieceOf(data, 2)); !largefile.Refused(err, "engine") {
		t.Fatalf("while the first piece arrives: %v", err)
	}
	eventually(t, "the upload is free", func() bool { return sendPart(other, "a", token, 2, pieceOf(data, 2)) == nil })
}

// A call that was ended notes no piece and gives no name.
func TestAnEndedCallChangesNothingMore(t *testing.T) {
	data, s := parted()
	root := rootDir(t)
	d, c := quiet(t, root)
	token, _ := begin(t, c, "a", s, nil)
	ctx, cancel := context.WithCancel(context.Background())
	fs.SetStep(d, func(step string) {
		if step == "part: synced" {
			cancel()
		}
	})
	err := d.Part(ctx, "a", token, 1, fs.MinPieceBytes, s.Pieces[0], bytes.NewReader(pieceOf(data, 1)))
	if !errors.Is(err, context.Canceled) {
		t.Errorf("part: %v", err)
	}
	fs.SetStep(d, nil)
	if _, held := begin(t, c, "a", s, token); len(held) != 0 {
		t.Errorf("held %v", held)
	}
	sendAll(t, c, "a", token, data)
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	fs.SetStep(d, func(step string) {
		if step == "commit: checked" {
			cancel()
		}
	})
	if _, err := d.Commit(ctx, "a", token, s.Pieces); !errors.Is(err, context.Canceled) {
		t.Errorf("commit: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "a")); !os.IsNotExist(err) {
		t.Errorf("the name was given: %v", err)
	}
}

// The bytes of a piece are synced before it is noted, and the name of a file before its upload goes.
func TestWhatIsSyncedAndWhen(t *testing.T) {
	data, s := parted()
	root := rootDir(t)
	d, c := quiet(t, root)
	token, _ := begin(t, c, "a", s, nil)
	var steps []string
	fs.SetStep(d, func(step string) { steps = append(steps, step) })
	sendAll(t, c, "a", token, data)
	if got := steps[:min(len(steps), 6)]; !slices.Equal(got, []string{
		"load: opened", "part: before the write", "part: written", "sync: a piece", "part: synced", "part: noted",
	}) {
		t.Errorf("a part: %v", got)
	}
	steps = nil
	if err := commitAt(c, "a", token, s); err != nil {
		t.Fatal(err)
	}
	if want := []string{"load: opened", "commit: checked", "commit: linked", "sync: the directories", "remove: the data", "sync: the directories"}; !slices.Equal(steps, want) {
		t.Errorf("commit: %v, want %v", steps, want)
	}
}
