//go:build unix

package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"atoom.id/blob/copies"
	"atoom.id/largefile/keep"
)

// The history of one seed ends by what happened in it and not by the time, so that a busy machine makes it slower and not
// emptier: at least these events while copies are damaged, and then these calls of Replace with no more damage.
const (
	historyCalls   = 7000
	historyDamaged = 60
	historyDeletes = 35
	historyUploads = 75
	historyWaits   = 900
	historyQuiet   = 400
	// historyLimit is far above what one seed takes: it is what ends a history that does not get there.
	historyLimit = 3 * time.Minute
)

var historyNames = []string{"a", "b", "c", "d", "e", "f", "g", "h"}

// unsure is the list of files behind a connection that fails: a write is not made, or is made and its answer is lost. After some
// permits the process stands still for longer than Late, and its clock has jumped on when it goes on.
type unsure struct {
	keep.Files
	roll func() int
	skew *atomic.Int64
}

func (u unsure) PutMark(ctx context.Context, store, name string, m copies.Mark, rev int64) (bool, error) {
	n := u.roll()
	if n < 4 {
		return false, errFault
	}
	ok, err := u.Files.PutMark(ctx, store, name, m, rev)
	if n < 8 {
		return false, errFault
	}
	return ok, err
}

func (u unsure) Permit(ctx context.Context, store, name string, rev int64, id [16]byte) (bool, error) {
	ok, err := u.Files.Permit(ctx, store, name, rev, id)
	switch n := u.roll(); {
	case !ok:
	case n < 6:
		time.Sleep(late + late/10)
		u.skew.Add(int64(2 * time.Minute))
	case n < 12:
		return false, errFault
	}
	return ok, err
}

func (u unsure) Answered(ctx context.Context, store, name string, id [16]byte, deleted bool) error {
	n := u.roll()
	if n < 8 {
		return errFault
	}
	err := u.Files.Answered(ctx, store, name, id, deleted)
	if n < 15 {
		return errFault
	}
	return err
}

// A host and several loops work on a few names in two stores while the stores lose, damage and do not answer, the list of files
// does not answer either, and calls are ended. The stores hold their two rules all the time, and where Replace says nil once
// nothing is damaged any more, the copy is right. After it, with no more faults, everything comes right.
//
// A seed gives the same choices but not the same order of the goroutines.
func TestARandomHistory(t *testing.T) {
	for _, seed := range []uint64{1, 2, 3} {
		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) {
			t.Cleanup(func() {
				if t.Failed() {
					t.Logf("failed with seed %d", seed)
				}
			})
			history(t, seed)
		})
	}
}

func chance(r *rand.Rand, percent int) bool { return r.IntN(100) < percent }

func history(t *testing.T, seed uint64) {
	h := newHall(t)
	// The faults of the stores, on a source of their own behind a lock.
	var fm sync.Mutex
	fr := rand.New(rand.NewPCG(seed, 0)) //nolint:gosec // a test
	roll := func() int {
		fm.Lock()
		defer fm.Unlock()
		return fr.IntN(100)
	}
	for _, s := range h.shops {
		s.faults(func() {
			s.corrupt = func(string) bool { return roll() < 3 }
			s.noRead = func(string) bool { return roll() < 3 }
			s.lost = func(string) bool { return roll() < 10 }
			s.del = func(string) deletion {
				switch n := roll(); {
				case n < 55:
					return deletion{}
				case n < 65:
					return deletion{lost: true}
				case n < 85:
					return deletion{after: time.Duration(1+roll()) * late / 200}
				}
				return deletion{never: true}
			}
		})
	}

	ctx, end := context.WithTimeout(context.Background(), historyLimit)
	defer end()
	var wg sync.WaitGroup
	var said sync.Map
	var calls, waits, damaged, quietReplaces atomic.Int64
	// Once quiet, nothing is damaged and nothing is read wrong; the other faults go on. A copy that Replace then says is right
	// stays so, whatever a delete from before does.
	var quiet atomic.Bool
	done := func() (deletes, creates int) {
		for _, s := range h.shops {
			deletes, creates = deletes+s.count("delete"), creates+s.count("create")
		}
		return deletes, creates
	}
	replace := func(ctx context.Context, k *keep.Keeper, store, n string) error {
		after := quiet.Load()
		err := k.Replace(ctx, n, opens(n))
		if after {
			quietReplaces.Add(1)
			if err == nil {
				said.Store([2]string{store, n}, true)
			}
		}
		return err
	}
	// The end: enough calls of Replace in the quiet part, and at least one of them said that a copy is right.
	wg.Go(func() {
		for ctx.Err() == nil {
			if quietReplaces.Load() >= historyQuiet {
				found := false
				said.Range(func(any, any) bool { found = true; return false })
				if found {
					end()
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
	})
	// run does one thing again and again until the history ends. Some calls are ended early.
	run := func(worker uint64, one func(context.Context, *rand.Rand) error) {
		r := rand.New(rand.NewPCG(seed, worker)) //nolint:gosec // a test
		wg.Go(func() {
			for ctx.Err() == nil {
				d := time.Minute
				if chance(r, 10) {
					d = time.Duration(r.IntN(10_000)) * time.Microsecond
				}
				cctx, cancel := context.WithTimeout(context.Background(), d)
				err := one(cctx, r)
				cancel()
				var wait *keep.WaitError
				if errors.As(err, &wait) {
					waits.Add(1)
				}
				calls.Add(1)
				time.Sleep(time.Duration(r.IntN(3000)) * time.Microsecond)
			}
		})
	}
	name := func(r *rand.Rand) string { return historyNames[r.IntN(len(historyNames))] }
	// The keepers of two processes for each store. A reading is due soon.
	soon := func(o *keep.KeeperOptions) {
		o.ReadBack = 20 * time.Millisecond
		var skew atomic.Int64
		o.Files = unsure{Files: o.Files, roll: roll, skew: &skew}
		o.Now = func() time.Time { return time.Now().Add(time.Duration(skew.Load())) }
	}
	keepers := map[string][]*keep.Keeper{}
	worker := uint64(1)
	for _, store := range storeNames {
		for range 2 {
			k := h.keeper(t, store, soon)
			keepers[store] = append(keepers[store], k)
			run(worker, func(ctx context.Context, r *rand.Rand) error {
				switch r.IntN(11) {
				case 0, 1, 2, 3:
					return k.Copy(ctx)
				case 4, 5, 6, 7:
					return k.ReadBack(ctx)
				case 8:
					return h.s.Look(ctx, store, name(r))
				}
				return k.FindGone(ctx)
			})
			run(worker+1, func(ctx context.Context, r *rand.Rand) error {
				return replace(ctx, k, store, name(r))
			})
			worker += 2
		}
	}
	// The host: a file comes in, again and again. Sometimes it stops after Reserve, and sometimes it records with no Reserve.
	for range 2 {
		run(worker, func(ctx context.Context, r *rand.Rand) error {
			n := name(r)
			f := recordOf(n)
			store := storeNames[r.IntN(2)]
			if !chance(r, 20) {
				err := pgx.BeginFunc(ctx, h.s.pool, func(tx pgx.Tx) error { return h.s.Reserve(ctx, tx, f) })
				var there *keep.RecordedError
				switch {
				case errors.As(err, &there):
					for _, store := range there.Damaged {
						err = errors.Join(err, replace(ctx, keepers[store][0], store, n))
					}
					return err
				case err != nil || chance(r, 10):
					return err
				}
			}
			if err := keep.Upload(ctx, h.clients[store], f, opens(n)); err != nil {
				return err
			}
			return pgx.BeginFunc(ctx, h.s.pool, func(tx pgx.Tx) error { return h.s.Record(ctx, tx, store, f) })
		})
		worker++
	}
	// The store damages and loses copies by itself, but not one that is marked bad or that a delete is noted for: a bad copy that
	// goes by itself between its last reading and the arrival of its delete lets a host's upload in under that delete. The design
	// says that this stays possible. The mark is locked while the store loses the copy, so that nothing changes it in between.
	enough := func() bool {
		deletes, creates := done()
		return calls.Load() >= historyCalls && damaged.Load() >= historyDamaged && waits.Load() >= historyWaits &&
			deletes >= historyDeletes && creates >= historyUploads
	}
	// One worker damages, so after it says quiet no damage follows.
	run(worker, func(_ context.Context, r *rand.Rand) error {
		store := storeNames[r.IntN(2)]
		s, n := h.shops[store], name(r)
		if quiet.Load() || enough() {
			if !quiet.Load() {
				for _, s := range h.shops {
					s.faults(func() { s.corrupt = nil })
				}
				time.Sleep(100 * time.Millisecond) // the readings that began before end
				quiet.Store(true)
			}
			time.Sleep(20 * time.Millisecond)
			return nil
		}
		err := pgx.BeginFunc(context.Background(), h.s.pool, func(tx pgx.Tx) error {
			var spare bool
			err := tx.QueryRow(context.Background(), h.s.q(`SELECT bad OR COALESCE(delete_at > now() - $3::interval, false) FROM $s.marks
				WHERE name = $1 AND store = $2 FOR UPDATE`), n, store, late).Scan(&spare)
			if errors.Is(err, pgx.ErrNoRows) {
				err = nil // not recorded yet: nothing can be deleted
			}
			if err != nil || spare {
				return err
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if _, ok := s.files[n]; ok && s.pending[n] == 0 && chance(r, 40) {
				damaged.Add(1)
				s.wrong[n] = 0
				if chance(r, 50) {
					delete(s.files, n)
				} else {
					s.files[n] = []byte("rot")
				}
			}
			return nil
		})
		if err != nil {
			t.Error(err)
		}
		time.Sleep(20 * time.Millisecond)
		return nil
	})
	wg.Wait()
	deletes, creates := done()
	t.Logf("%d calls, %d copies damaged or lost, %d deletes, %d uploads, %d waits, %d calls of Replace when quiet",
		calls.Load(), damaged.Load(), deletes, creates, waits.Load(), quietReplaces.Load())
	// A history in which little happened proves little. It ends here only by the limit of its time.
	if !quiet.Load() || quietReplaces.Load() < historyQuiet {
		t.Errorf("the history did not come to what it is for in %s", historyLimit)
	}

	for _, s := range h.shops {
		s.faults(func() { s.corrupt, s.noRead, s.lost, s.del = nil, nil, nil, nil })
		s.landing.Wait()
	}
	right := 0
	said.Range(func(key, _ any) bool {
		at := key.([2]string)
		if right++; !h.shops[at[0]].right(at[1]) {
			t.Errorf("Replace said nil for %s in %s, and the store does not hold it", at[1], at[0])
		}
		return true
	})
	if right == 0 {
		t.Error("Replace never said nil after the last damage")
	}
	settle(t, h)
}

// settle runs the rounds and Replace until every recorded file is right in each store and every mark says so.
func settle(t *testing.T, h *hall) {
	t.Helper()
	ctx := context.Background()
	time.Sleep(late)
	rows, err := h.s.pool.Query(ctx, h.s.q(`SELECT name FROM $s.files WHERE state = 'recorded' ORDER BY name`))
	if err != nil {
		t.Fatal(err)
	}
	recorded, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(recorded) == 0 {
		t.Fatal(recorded, err)
	}
	all := func(o *keep.KeeperOptions) { o.ReadBack = time.Microsecond }
	keepers := map[string]*keep.Keeper{}
	for _, store := range storeNames {
		keepers[store] = h.keeper(t, store, all)
	}
	var wrong []string
	var last []error
	for range 10 {
		wrong, last = nil, nil
		for _, store := range storeNames {
			k := keepers[store]
			if err := errors.Join(k.Copy(ctx), k.ReadBack(ctx), k.FindGone(ctx)); err != nil {
				last = append(last, err)
			}
		}
		for _, store := range storeNames {
			for _, n := range recorded {
				m := h.s.mark(t, store, n).Mark
				right := h.shops[store].right(n)
				if right && !m.Put.IsZero() && !m.Bad && !m.Missing {
					continue
				}
				wrong = append(wrong, fmt.Sprintf("%s in %s: right %v, mark %+v", n, store, right, m))
				if err := keepers[store].Replace(ctx, n, opens(n)); err != nil {
					last = append(last, err)
				}
			}
		}
		if len(wrong) == 0 && len(last) == 0 {
			return
		}
		time.Sleep(late)
	}
	t.Fatalf("it does not come right: %v; %v", wrong, last)
}
