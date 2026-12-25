package postgres_test

// What ends or refuses an Export: its longest duration, a standby and a session that may not write.

import (
	"context"
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgxpool"

	atoomsocket "atoom.id/socket"
	"atoom.id/store/export"
	storev1alpha1 "atoom.id/store/gen/atoom/store/v1alpha1"
	"atoom.id/store/gen/atoom/store/v1alpha1/storev1alpha1connect"
	"atoom.id/store/postgres"
)

// exportAll reads a whole export and returns the number of its items.
func exportAll(c storev1alpha1connect.ItemServiceClient, prefixes ...string) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	req := &storev1alpha1.ExportRequest{}
	for _, p := range prefixes {
		req.Prefixes = append(req.Prefixes, []byte(p))
	}
	stream, err := c.Export(ctx, connect.NewRequest(req))
	if err != nil {
		return 0, err
	}
	defer func() { _ = stream.Close() }()
	n := 0
	_, err = export.Read(stream, nil, func(*storev1alpha1.StoredItem) error { n++; return nil })
	return n, err
}

// An export whose caller stops reading is ended at its longest duration: its place is free for the next one while the caller still has
// not read, and the caller then gets the refusal and no end message.
func TestAnExportIsEndedAtItsLongestDuration(t *testing.T) {
	const most = 3 * time.Second
	s := newStore(t, func(o *postgres.Options) { o.MaxExportDuration = most })
	// More than the buffers between the driver and a caller hold. Bytes that do not compress, or the connection would hold all of it.
	noise := make([]byte, 100<<10)
	random := rand.NewChaCha8([32]byte{1})
	_, _ = random.Read(noise)
	for i := range 100 {
		if _, err := s.c.Transact(context.Background(), connect.NewRequest(&storev1alpha1.TransactRequest{
			Puts: []*storev1alpha1.Put{{Key: fmt.Appendf(nil, "big/%03d", i), Value: noise}},
		})); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	began := time.Now()
	slow, err := s.c.Export(ctx, connect.NewRequest(&storev1alpha1.ExportRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = slow.Close() }()
	if !slow.Receive() {
		t.Fatalf("no first message: %v", slow.Err())
	}
	if _, err := exportAll(s.c, "none/"); reason(err) != "resource_exhausted/busy" {
		t.Fatalf("a second export: %v", err)
	}
	// Nothing reads the first one, and its place comes free by itself.
	for {
		_, err := exportAll(s.c, "none/")
		if err == nil {
			break
		}
		if reason(err) != "resource_exhausted/busy" || time.Since(began) > most+20*time.Second {
			t.Fatalf("the export is still held after %s: %v", time.Since(began), err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if held := time.Since(began); held < most {
		t.Fatalf("the place was free after %s, before the longest duration %s", held, most)
	}
	for slow.Receive() {
		if slow.Msg().GetEnd() != nil {
			t.Fatal("an export that ran too long ended as a whole one")
		}
	}
	if got := reason(slow.Err()); got != "deadline_exceeded/duration" {
		t.Fatalf("the export ended with %s", got)
	}
}

// An export on a standby is refused before anything is sent, and served on a primary. The server is the fake of durability_test.go: it
// shows what the driver does with the answer of pg_is_in_recovery(), not how a real standby behaves.
func TestAnExportOnAStandbyIsRefused(t *testing.T) {
	if n, err := exportAll(fakeClient(t, fakePool(t, "on", false))); err != nil || n != 0 {
		t.Fatalf("on a primary: %d items, %v", n, err)
	}
	if _, err := exportAll(fakeClient(t, fakePool(t, "on", true))); codeAndReason(err) != "unavailable/engine" {
		t.Fatalf("on a standby: %s", codeAndReason(err))
	}
}

// A session that may not write (default_transaction_read_only, as an administrator sets it on a database or a role) is refused every
// write, Restore included, and nothing is written. An export is served in it: it writes nothing.
func TestAReadOnlySessionRefusesAWriteAndServesAnExport(t *testing.T) {
	s := newStore(t)
	s.put(t, "k/held", false, nil)

	cfg := s.pool.Config()
	cfg.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	svc, err := postgres.New(postgres.Options{Pool: pool, Schema: s.schema, AllowRestore: true})
	if err != nil {
		t.Fatal(err)
	}
	path, h := svc.Handler()
	hc, stop := atoomsocket.InProcess(path, h)
	t.Cleanup(stop)
	c := storev1alpha1connect.NewItemServiceClient(hc, "http://store")

	ctx := context.Background()
	_, err = c.Restore(ctx, connect.NewRequest(&storev1alpha1.RestoreRequest{Items: []*storev1alpha1.StoredItem{
		{Item: &storev1alpha1.DriverItem{Key: []byte("k/restored"), Version: 7}},
	}}))
	if got := codeAndReason(err); got != "unavailable/engine" {
		t.Fatalf("a restore: %s", got)
	}
	_, err = c.Transact(ctx, connect.NewRequest(&storev1alpha1.TransactRequest{Puts: []*storev1alpha1.Put{{Key: []byte("k/put")}}}))
	if got := codeAndReason(err); got != "unavailable/engine" {
		t.Fatalf("a transact: %s", got)
	}
	if n, err := exportAll(c); err != nil || n != 1 {
		t.Fatalf("an export: %d items, %v; want the one item and no other", n, err)
	}
}
