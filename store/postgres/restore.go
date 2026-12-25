package postgres

import (
	"context"
	"fmt"
	"strings"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"

	storev1alpha1 "atoom.id/store/gen/atoom/store/v1alpha1"
)

const (
	// maxRestore is the most items one Restore carries, by the contract (rules::MAX_RESTORE of the Rust engines).
	maxRestore = 100
	// maxRestoreVersion is the highest version a Restore takes: a version is a bigint that each change adds one to, so an item restored at
	// the end of its range could never be changed again (rules::MAX_RESTORE_VERSION).
	maxRestoreVersion = 1 << 62
)

// restoreItem is an item of a Restore, checked: the fields as the tables keep them, the index entries sorted and without repeats.
type restoreItem struct {
	key     string
	version int64
	value   []byte
	expires *int64
	counter int64
	logged  bool
	names   []string
	values  [][]byte
}

// checkRestore checks a Restore request whole, before anything is read (rules::check_restore of the Rust engines, with the bounds this
// engine has for an index entry), and returns its items in order.
func checkRestore(req *storev1alpha1.RestoreRequest) ([]restoreItem, error) {
	invalid := func(reason, path string) error { return refuse(connect.CodeInvalidArgument, reason, path) }
	if len(req.GetItems()) > maxRestore {
		return nil, batch("items")
	}
	seen := make(map[string]bool, len(req.GetItems()))
	items := make([]restoreItem, 0, len(req.GetItems()))
	for i, stored := range req.GetItems() {
		it := stored.GetItem()
		path := fmt.Sprintf("items[%d].item", i)
		if err := checkKey(it.GetKey(), path+".key"); err != nil {
			return nil, err
		}
		if seen[string(it.GetKey())] {
			return nil, batch(path + ".key")
		}
		seen[string(it.GetKey())] = true
		if it.GetVersion() == 0 || it.GetVersion() > maxRestoreVersion {
			return nil, invalid("version", path+".version")
		}
		if it.GetCounter() < 0 {
			return nil, invalid("counter", path+".counter")
		}
		for j, e := range it.GetIndexes() {
			switch {
			case e.GetName() == "" || len(e.GetName()) > maxIndexName || strings.ContainsRune(e.GetName(), 0):
				return nil, invalid("index", fmt.Sprintf("%s.indexes[%d].name", path, j))
			case len(e.GetValue()) > maxIndexValue:
				return nil, invalid("index", fmt.Sprintf("%s.indexes[%d].value", path, j))
			}
		}
		r := restoreItem{key: string(it.GetKey()), version: int64(it.GetVersion()), value: nonNil(it.GetValue()), counter: it.GetCounter(), logged: stored.GetLogged()} //nolint:gosec // at most 2^62
		if it.GetExpiresAt() != nil {
			ms := tsToMs(it.GetExpiresAt())
			r.expires = &ms
		}
		r.names, r.values = entries(it.GetIndexes())
		items = append(items, r)
	}
	return items, nil
}

// Restore writes items at the version they had, each only where the store holds nothing under its key (store/docs/store-port.md "Restore").
// It is one transaction: the advisory locks of every key in the one order that every transaction takes them, so that no Transact or Add on
// one of the keys runs beside it, then one statement for each item. An item that is past its expiry is not written and its key is not
// looked at. A row that is there, past its expiry or not, is never changed: the statement compares it with the item and says so.
func (s *Service) Restore(ctx context.Context, req *connect.Request[storev1alpha1.RestoreRequest]) (*connect.Response[storev1alpha1.RestoreResponse], error) {
	if !s.restore {
		return nil, s.refused(ctx, "Restore", refuse(connect.CodeUnimplemented, "restore", ""))
	}
	items, err := checkRestore(req.Msg)
	if err != nil {
		return nil, s.refused(ctx, "Restore", err)
	}
	now := s.nowMs()
	outcomes := make([]storev1alpha1.RestoreOutcome, len(items))
	var keys [][]byte
	for i, it := range items {
		if it.expires != nil && *it.expires <= now {
			outcomes[i] = storev1alpha1.RestoreOutcome_RESTORE_OUTCOME_EXPIRED
			continue
		}
		keys = append(keys, []byte(it.key))
	}
	if len(keys) == 0 {
		return connect.NewResponse(&storev1alpha1.RestoreResponse{Outcomes: outcomes}), nil
	}
	// The insert writes nothing over a row that is there, and the entries and the log row are written only with it. The last SELECT reads
	// the tables as they were before the statement, so same is about the row that was there, and is false when there was none.
	q := fmt.Sprintf(`WITH i AS (
	INSERT INTO %[1]s (key, version, value, expires_at, logged, counter) VALUES ($1, $2, $3, $4, $5, $6)
	ON CONFLICT (key) DO NOTHING RETURNING key, version),
e AS (INSERT INTO %[2]s (name, value, key) SELECT n, v, i.key FROM i, unnest($7::text[], $8::bytea[]) AS x(n, v)),
h AS (UPDATE %[3]s SET log_head = log_head + 1 WHERE id = 1 AND $5::boolean AND EXISTS (SELECT 1 FROM i) RETURNING log_head),
l AS (INSERT INTO %[4]s (seq, key, version, deleted, logged_at) SELECT h.log_head, i.key, i.version, false, $9 FROM i, h)
SELECT EXISTS (SELECT 1 FROM i),
	EXISTS (SELECT 1 FROM %[1]s o WHERE o.key = $1 AND o.version = $2 AND o.value = $3 AND o.expires_at IS NOT DISTINCT FROM $4
		AND o.logged = $5 AND o.counter = $6
		AND ARRAY(SELECT x.name FROM %[2]s x WHERE x.key = $1 ORDER BY x.name, x.value) = $7::text[]
		AND ARRAY(SELECT x.value FROM %[2]s x WHERE x.key = $1 ORDER BY x.name, x.value) = $8::bytea[])`,
		s.t.items, s.t.entries, s.t.meta, s.t.log)
	err = pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		b := &pgx.Batch{}
		b.Queue(`SELECT pg_advisory_xact_lock(id) FROM unnest($1::bigint[]) AS id`, s.lockIDs(keys))
		for i, it := range items {
			if outcomes[i] != storev1alpha1.RestoreOutcome_RESTORE_OUTCOME_UNSPECIFIED {
				continue
			}
			b.Queue(q, it.key, it.version, it.value, it.expires, it.logged, it.counter, it.names, it.values, now).QueryRow(func(r pgx.Row) error {
				var made, same bool
				if err := r.Scan(&made, &same); err != nil {
					return err
				}
				switch {
				case made:
					outcomes[i] = storev1alpha1.RestoreOutcome_RESTORE_OUTCOME_RESTORED
				case same:
					outcomes[i] = storev1alpha1.RestoreOutcome_RESTORE_OUTCOME_SAME
				default:
					outcomes[i] = storev1alpha1.RestoreOutcome_RESTORE_OUTCOME_TAKEN
				}
				return nil
			})
		}
		return tx.SendBatch(ctx, b).Close()
	})
	if err != nil {
		return nil, s.failed(ctx, "Restore", err)
	}
	return connect.NewResponse(&storev1alpha1.RestoreResponse{Outcomes: outcomes}), nil
}
