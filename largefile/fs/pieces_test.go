package fs_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect"

	"atoom.id/largefile"
	"atoom.id/largefile/conformance"
	"atoom.id/largefile/fs"
	largefilev1alpha1 "atoom.id/largefile/gen/atoom/largefile/v1alpha1"
)

const childKill = "ATOOM_TEST_LARGEFILE_KILL"

// killAt ends the process with SIGKILL at a step, "name#n" for the nth time it is reached.
func killAt(d *fs.Driver, point string) {
	if point == "" {
		return
	}
	name, nth, _ := strings.Cut(point, "#")
	left, _ := strconv.Atoi(nth)
	left = max(left, 1)
	fs.SetStep(d, func(step string) {
		if step == name {
			if left--; left == 0 {
				_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
				select {}
			}
		}
	})
}

// parted is a file of three pieces, the last one short.
func parted() (data []byte, s largefile.Sums) {
	data = make([]byte, 2*fs.MinPieceBytes+4321)
	_, _ = (&pattern{size: int64(len(data))}).Read(data)
	h := largefile.NewHasher(fs.MinPieceBytes)
	_, _ = h.Write(data)
	return data, h.Sum()
}

func send(c largefile.Client, path string, data []byte, s largefile.Sums, token *[]byte) error {
	_, err := largefile.PutPieces(context.Background(), c, path, s, bytes.NewReader(data), largefile.PiecesOptions{
		Token: *token, Begun: func(_ context.Context, t []byte) error { *token = t; return nil },
	})
	return err
}

func begin(t *testing.T, c largefile.Client, path string, s largefile.Sums, token []byte) (next []byte, held []int) {
	t.Helper()
	res, err := c.Begin(context.Background(), connect.NewRequest(&largefilev1alpha1.BeginRequest{
		Path: path, Size: uint64(s.Size), Sha256: s.SHA256[:], PieceBytes: uint64(s.PieceBytes), Token: token, //nolint:gosec // sizes
	}))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range res.Msg.GetHeld() {
		held = append(held, int(p.GetNumber()))
	}
	return res.Msg.GetToken(), held
}

func sendPart(c largefile.Client, path string, token []byte, number int, d []byte) error {
	sum := sha256.Sum256(d)
	stream := c.Part(context.Background())
	_ = stream.Send(&largefilev1alpha1.PartRequest{Content: &largefilev1alpha1.PartRequest_Header{Header: &largefilev1alpha1.PartHeader{
		Path: path, Token: token, Number: uint32(number), Size: uint64(len(d)), Sha256: sum[:], //nolint:gosec // small
	}}})
	for len(d) > 0 {
		n := min(len(d), largefile.ChunkBytes)
		if stream.Send(&largefilev1alpha1.PartRequest{Content: &largefilev1alpha1.PartRequest_Chunk{Chunk: d[:n]}}) != nil {
			break
		}
		d = d[n:]
	}
	_, err := stream.CloseAndReceive()
	return err
}

func abort(t *testing.T, c largefile.Client, path string, token []byte) {
	t.Helper()
	if _, err := c.Abort(context.Background(), connect.NewRequest(&largefilev1alpha1.AbortRequest{Path: path, Token: token})); err != nil {
		t.Fatal(err)
	}
}

func holds(t *testing.T, root, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(root, path)) //nolint:gosec // the test's own directory
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("the file has %d bytes, want %d: %v", len(got), len(want), err)
	}
}

// driverProcess starts the driver in a process of its own, to be killed at a step.
func driverProcess(t *testing.T, root, point string) (largefile.Client, func() error) {
	t.Helper()
	dir, err := os.MkdirTemp("", "lf")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "s")
	cmd := exec.Command(os.Args[0]) //nolint:gosec // this test binary
	cmd.Env = append(os.Environ(), childRoot+"="+root, childSocket+"="+sock, childKill+"="+point)
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ended := false
	t.Cleanup(func() {
		if !ended {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	eventually(t, "the socket", func() bool { _, err := os.Stat(sock); return err == nil })
	return conformance.Dial(sock), func() error { ended = true; return cmd.Wait() }
}

// The driver is killed at each step of an upload. The next try, with the token that the sender kept, ends with the file, sends
// again only what was not noted, and leaves nothing beside the file but what Sweep removes.
func TestAKilledUploadGoesOn(t *testing.T) {
	data, s := parted()
	for _, c := range []struct {
		point string
		held  []int // what the next Begin holds
		taken bool  // the name holds the file already
		swept int   // uploads that only their age removes: their token never reached the sender
	}{
		{point: "begin: made the data", swept: 1},
		{point: "begin: made the state", swept: 1},
		{point: "part: before the write#2", held: []int{1}},
		{point: "part: written#2", held: []int{1}},
		{point: "part: synced#2", held: []int{1}},
		{point: "part: noted#2", held: []int{1, 2}},
		{point: "part: noted#3", held: []int{1, 2, 3}},
		{point: "commit: checked", held: []int{1, 2, 3}},
		{point: "commit: linked", taken: true},
		{point: "remove: the data", taken: true},
	} {
		t.Run(c.point, func(t *testing.T) {
			root := rootDir(t)
			client, wait := driverProcess(t, root, c.point)
			var token []byte
			if err := send(client, "d/a", data, s, &token); err == nil {
				t.Fatal("the upload ended well on a killed driver")
			}
			if err := wait(); err == nil || !strings.Contains(err.Error(), "killed") {
				t.Fatalf("the driver was not killed: %v", err)
			}
			d, again := open(t, fs.Options{Root: root, Logger: slog.New(slog.DiscardHandler)})
			if c.taken {
				holds(t, root, "d/a", data)
				if err := send(again, "d/a", data, s, &token); !largefile.Refused(err, "taken") {
					t.Fatalf("the next try: %v", err)
				}
				abort(t, again, "d/a", token)
			} else {
				if _, err := os.Lstat(filepath.Join(root, "d/a")); !os.IsNotExist(err) {
					t.Fatalf("an unfinished upload has the name: %v", err)
				}
				if token != nil {
					if _, held := begin(t, again, "d/a", s, token); !slices.Equal(held, c.held) {
						t.Errorf("held %v, want %v", held, c.held)
					}
				}
				if err := send(again, "d/a", data, s, &token); err != nil {
					t.Fatalf("going on: %v", err)
				}
			}
			holds(t, root, "d/a", data)
			time.Sleep(20 * time.Millisecond)
			n, err := d.Sweep(context.Background(), 10*time.Millisecond)
			if err != nil || n != c.swept {
				t.Errorf("Sweep removed %d, want %d: %v", n, c.swept, err)
			}
			if names := regular(t, root); !slices.Equal(names, []string{"d/a"}) {
				t.Errorf("left: %v", names)
			}
			holds(t, root, "d/a", data)
		})
	}
}

// After a crash between the link and the removal of the upload, the data of the upload is the file of the store: no call of the
// upload writes to it.
func TestAnUploadNeverWritesToAFileOfTheStore(t *testing.T) {
	data, s := parted()
	root := rootDir(t)
	client, wait := driverProcess(t, root, "commit: linked")
	var token []byte
	_ = send(client, "a", data, s, &token)
	_ = wait()
	_, again := open(t, fs.Options{Root: root, Logger: slog.New(slog.DiscardHandler)})
	other := bytes.Repeat([]byte{7}, int(fs.MinPieceBytes))
	if err := sendPart(again, "a", token, 1, other); !largefile.Refused(err, "absent") {
		t.Errorf("a part with other bytes: %v", err)
	}
	holds(t, root, "a", data)
	// The same list commits again: only the removal was left to do.
	list := make([][]byte, len(s.Pieces))
	for i := range s.Pieces {
		list[i] = s.Pieces[i][:]
	}
	if _, err := again.Commit(context.Background(), connect.NewRequest(&largefilev1alpha1.CommitRequest{Path: "a", Token: token, Pieces: list})); err != nil {
		t.Fatalf("commit again: %v", err)
	}
	holds(t, root, "a", data)
	if names := regular(t, root); !slices.Equal(names, []string{"a"}) {
		t.Errorf("left: %v", names)
	}
}

func uploadFiles(t *testing.T, root string) (data, state string) {
	t.Helper()
	for _, n := range regular(t, root) {
		switch {
		case strings.HasSuffix(n, ".state"):
			state = filepath.Join(root, n)
		case strings.HasPrefix(filepath.Base(n), ".up-"):
			data = filepath.Join(root, n)
		}
	}
	if data == "" || state == "" {
		t.Fatal("no upload in the directory")
	}
	return data, state
}

// A piece that the disk has changed is found at Commit, and only that one is sent again. A record that a crash left half written
// shifts nothing.
func TestAPieceThatReadsWrongIsSentAgain(t *testing.T) {
	data, s := parted()
	root := rootDir(t)
	_, c := open(t, fs.Options{Root: root})
	token, _ := begin(t, c, "a", s, nil)
	if err := sendPart(c, "a", token, 1, data[:fs.MinPieceBytes]); err != nil {
		t.Fatal(err)
	}
	dataFile, state := uploadFiles(t, root)
	f, err := os.OpenFile(state, os.O_WRONLY|os.O_APPEND, 0) //nolint:gosec // the test's own directory
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.Write([]byte{0, 0, 0, 2, 1, 9, 9}) // half a record
	_ = f.Close()
	for n, d := range [][]byte{data[fs.MinPieceBytes : 2*fs.MinPieceBytes], data[2*fs.MinPieceBytes:]} {
		if err := sendPart(c, "a", token, n+2, d); err != nil {
			t.Fatal(err)
		}
	}
	if _, held := begin(t, c, "a", s, token); !slices.Equal(held, []int{1, 2, 3}) {
		t.Fatalf("held %v after a half written record", held)
	}
	w, err := os.OpenFile(dataFile, os.O_WRONLY, 0) //nolint:gosec // the test's own directory
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.WriteAt([]byte("rot"), fs.MinPieceBytes+17)
	_ = w.Close()
	if err := send(c, "a", data, s, &token); !largefile.Refused(err, "digest") {
		t.Fatalf("a commit over a changed piece: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "a")); !os.IsNotExist(err) {
		t.Fatalf("the name was given: %v", err)
	}
	if _, held := begin(t, c, "a", s, token); !slices.Equal(held, []int{1, 3}) {
		t.Errorf("held %v, want the changed piece taken back", held)
	}
	if err := send(c, "a", data, s, &token); err != nil {
		t.Fatal(err)
	}
	holds(t, root, "a", data)
}

// A held piece is taken back before other bytes are written over it.
func TestAHeldPieceIsNotedOnlyWhenItIsOnDisk(t *testing.T) {
	data, s := parted()
	root := rootDir(t)
	d, c := open(t, fs.Options{Root: root, Logger: slog.New(slog.DiscardHandler)})
	token, _ := begin(t, c, "a", s, nil)
	if err := sendPart(c, "a", token, 1, data[:fs.MinPieceBytes]); err != nil {
		t.Fatal(err)
	}
	var heldMeanwhile []int
	fs.SetStep(d, func(step string) {
		if step == "part: written" {
			_, heldMeanwhile = begin(t, c, "a", s, token)
		}
	})
	if err := sendPart(c, "a", token, 1, bytes.Repeat([]byte{7}, int(fs.MinPieceBytes))); err != nil {
		t.Fatal(err)
	}
	if len(heldMeanwhile) != 0 {
		t.Errorf("held %v while other bytes were written there", heldMeanwhile)
	}
}

// wholeOf is s with the hash of other bytes as that of the whole, and the pieces as they were.
func wholeOf(s largefile.Sums, b []byte) largefile.Sums {
	s.SHA256 = sha256.Sum256(b)
	return s
}

// The sender reads all of the source, the held pieces too, and checks each piece and the whole. A source that does not fit ends
// the upload; one that fails leaves it.
func TestTheSenderChecksTheSource(t *testing.T) {
	data, s := parted()
	changed := func(at int) []byte {
		b := bytes.Clone(data)
		b[at]++
		return b
	}
	broke := errors.New("the disk")
	other := s
	other.SHA256[0]++
	for name, c := range map[string]struct {
		source io.Reader
		sums   largefile.Sums
		want   error
		left   int // files of the upload that stay
	}{
		"a held piece changed": {bytes.NewReader(changed(17)), s, largefile.ErrDigest, 0},
		"a later one changed":  {bytes.NewReader(changed(len(data) - 1)), s, largefile.ErrDigest, 0},
		"short":                {bytes.NewReader(data[:len(data)-1]), s, largefile.ErrDigest, 0},
		"long":                 {io.MultiReader(bytes.NewReader(data), strings.NewReader("x")), s, largefile.ErrDigest, 0},
		"another whole":        {bytes.NewReader(data), other, largefile.ErrDigest, 0},
		"a held piece that only its own hash shows": {bytes.NewReader(changed(17)), wholeOf(s, changed(17)), largefile.ErrDigest, 0},
		"broken":            {io.MultiReader(bytes.NewReader(data[:fs.MinPieceBytes+10]), errReader{broke}), s, broke, 2},
		"broken at the end": {io.MultiReader(bytes.NewReader(data), errReader{broke}), s, broke, 2},
	} {
		t.Run(name, func(t *testing.T) {
			root := rootDir(t)
			_, client := open(t, fs.Options{Root: root, Logger: slog.New(slog.DiscardHandler)})
			token, _ := begin(t, client, "a", c.sums, nil)
			if err := sendPart(client, "a", token, 1, data[:fs.MinPieceBytes]); err != nil {
				t.Fatal(err)
			}
			_, err := largefile.PutPieces(context.Background(), client, "a", c.sums, c.source, largefile.PiecesOptions{Token: token})
			if !errors.Is(err, c.want) {
				t.Errorf("%v, want %v", err, c.want)
			}
			if names := regular(t, root); len(names) != c.left || slices.Contains(names, "a") {
				t.Errorf("on the disk: %v", names)
			}
		})
	}
}

// Nothing is sent of a commit that the host holds back: the pieces stay for the next call.
func TestAHeldBackCommit(t *testing.T) {
	data, s := parted()
	root := rootDir(t)
	_, c := open(t, fs.Options{Root: root})
	wait := errors.New("wait")
	var token []byte
	_, err := largefile.PutPieces(context.Background(), c, "a", s, bytes.NewReader(data), largefile.PiecesOptions{
		Begun:        func(_ context.Context, t []byte) error { token = t; return nil },
		BeforeCommit: func(context.Context) error { return wait },
	})
	if !errors.Is(err, wait) || stat(c, "a") == nil {
		t.Fatalf("%v", err)
	}
	if _, held := begin(t, c, "a", s, token); !slices.Equal(held, []int{1, 2, 3}) {
		t.Errorf("held %v", held)
	}
}

// Sweep removes what is old and no call works on, and nothing else; an upload that one works on refuses a second.
func TestSweepAndTheLock(t *testing.T) {
	data, s := parted()
	root := rootDir(t)
	d, c := open(t, fs.Options{Root: root, Logger: slog.New(slog.DiscardHandler)})
	ctx := context.Background()
	if err := put(c, "kept", "a file"); err != nil {
		t.Fatal(err)
	}
	token, _ := begin(t, c, "a", s, nil)
	if n, err := d.Sweep(ctx, time.Hour); err != nil || n != 0 {
		t.Fatalf("a young upload: %d removed, %v", n, err)
	}
	old := time.Now().Add(-2 * time.Hour)
	dataFile, state := uploadFiles(t, root)
	for _, f := range []string{dataFile, state, filepath.Join(root, "kept")} {
		if err := os.Chtimes(f, old, old); err != nil {
			t.Fatal(err)
		}
	}
	var second error
	var swept int
	// A connection of its own: the first call stands still and does not take its bytes.
	other, stop := conformance.InProcess(d.Handler())
	t.Cleanup(stop)
	fs.SetStep(d, func(step string) {
		if step == "part: before the write" {
			second = sendPart(other, "a", token, 2, data[fs.MinPieceBytes:2*fs.MinPieceBytes])
			swept, _ = d.Sweep(ctx, time.Hour)
		}
	})
	if err := sendPart(c, "a", token, 1, data[:fs.MinPieceBytes]); err != nil {
		t.Fatal(err)
	}
	fs.SetStep(d, nil)
	if !largefile.Refused(second, "engine") {
		t.Errorf("a second call on one upload: %v", second)
	}
	if swept != 0 {
		t.Errorf("Sweep removed an upload that a call worked on")
	}
	for _, f := range []string{dataFile, state} {
		if err := os.Chtimes(f, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := d.Sweep(ctx, time.Hour); err != nil || n != 1 {
		t.Errorf("an old upload: %d removed, %v", n, err)
	}
	if names := regular(t, root); !slices.Equal(names, []string{"kept"}) {
		t.Errorf("left: %v", names)
	}
}
