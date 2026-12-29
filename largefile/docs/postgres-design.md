# The state of large files in the host's database

The design of `atoom.id/largefile/postgres` and of what [`keep`](../keep/README.md) still needs, for step 3 of [record 0093](../../docs/decisions/0093-large-files-are-a-port-of-their-own.md), sections 6 and 7. **Not built, and no SQL of this page was run.** Where it goes further than the record it says **(Q1)** and so on: [the open questions](#8-open-questions), whose proposals the text follows. It assumes the delete service of the same step: `largefile.DeleteClient`, whose `Delete(path)` succeeds when the bytes are gone or were not there, and is refused with `locked` or `rule`.

A **file** is one name. A **mark** is what is known of a file in one store. An **order** is a deletion that must happen in one store. A **claim** is the right of one uploader to a reserved name. A **turn** is the right of one process to work on one store. **Late** is a setting, 12 hours by default: the longest time after which a call that was sent to a store can still take effect. It must be longer than every driver's largest time for an upload (6 h by default), with room for the store's own work **(Q3)**.

## 1. The tables

They are in a PostgreSQL schema of their own, which the host names. Names have the collation `C`, byte by byte, as `copies` compares them.

```text
          Reserve            Record             Order             the last order closed
  (none) ─────────► reserved ───────► recorded ───────► ordered ──────────────────────► done
                       └───── GiveUp, GiveUpLate ─────────► ▲ └◄── found by a listing ───┘
```

```sql
CREATE TABLE versions (version integer PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now());
-- One row, only to be locked: FOR SHARE by whoever makes a row for each store, FOR UPDATE by whoever changes the list of stores.
CREATE TABLE gate (id smallint PRIMARY KEY CHECK (id = 1)); INSERT INTO gate VALUES (1);
CREATE TABLE stores (
  name text COLLATE "C" PRIMARY KEY CHECK (octet_length(name) BETWEEN 1 AND 63),
  filled_to text COLLATE "C" NOT NULL DEFAULT '', filled_at timestamptz, -- how far AddStore came with older files, and when it ended
  turn uuid, turn_until timestamptz,                                     -- who works on the store
  position text NOT NULL DEFAULT '',                                     -- where FindGone came to
  retired_at timestamptz,                                                -- the row stays, so the name is never used again
  CHECK ((turn IS NULL) = (turn_until IS NULL)), CHECK (retired_at IS NULL OR turn IS NULL)
);
CREATE TABLE files (
  name text COLLATE "C" PRIMARY KEY CHECK (octet_length(name) BETWEEN 1 AND 1024),
  state text NOT NULL CHECK (state IN ('reserved', 'recorded', 'ordered', 'done')),
  size bigint NOT NULL CHECK (size >= 0), sha256 bytea CHECK (octet_length(sha256) = 32),
  piece_bytes bigint NOT NULL CHECK (piece_bytes >= 0), pieces bytea NOT NULL, -- 32 octets a piece, joined; empty: recorded without
  first_store text COLLATE "C" NOT NULL REFERENCES stores (name), claim uuid, claim_until timestamptz,
  reserved_at timestamptz NOT NULL, recorded_at timestamptz, ordered_at timestamptz, done_at timestamptz,
  repair_store text COLLATE "C" REFERENCES stores (name),                -- the one store whose bad copy may be deleted now
  repair_at timestamptz,                                                 -- when a delete for a repair was last sent
  CHECK ((state = 'reserved') = (claim IS NOT NULL)), CHECK ((claim IS NULL) = (claim_until IS NULL)),
  CHECK (state <> 'recorded' OR recorded_at IS NOT NULL),
  CHECK ((state IN ('ordered', 'done')) = (ordered_at IS NOT NULL)), CHECK ((state = 'done') = (done_at IS NOT NULL)),
  CHECK (sha256 IS NOT NULL OR state IN ('ordered', 'done')), CHECK (repair_store IS NULL OR state = 'recorded'),
  CHECK (octet_length(pieces) = 0 OR (size > 0 AND piece_bytes > 0 AND octet_length(pieces) = 32 * ((size - 1) / piece_bytes + 1)))
);
CREATE INDEX files_reserved ON files (claim_until, name) WHERE state = 'reserved';
CREATE INDEX files_repair ON files (repair_store, name) WHERE repair_store IS NOT NULL;
-- One row for each recorded file and each store that is not retired, made with the record: put_at NULL is "not there yet".
CREATE TABLE marks (
  name text COLLATE "C" NOT NULL REFERENCES files (name), store text COLLATE "C" NOT NULL REFERENCES stores (name),
  recorded_at timestamptz NOT NULL,                                      -- that of the file, for the index
  put_at timestamptz, found_at timestamptz, bad boolean NOT NULL DEFAULT false, missing boolean NOT NULL DEFAULT false, -- copies.Mark
  look boolean NOT NULL DEFAULT false,                                   -- somebody saw it fail: read it again soon
  PRIMARY KEY (name, store),
  CHECK (put_at IS NOT NULL OR (found_at IS NULL AND NOT bad AND NOT look)), CHECK (bad OR NOT missing)
);
CREATE INDEX marks_open ON marks (store, recorded_at, name) WHERE put_at IS NULL OR bad OR look;
CREATE INDEX marks_due ON marks (store, COALESCE(found_at, timestamptz '-infinity'), name) WHERE put_at IS NOT NULL AND NOT bad;
CREATE TABLE orders (
  name text COLLATE "C" NOT NULL REFERENCES files (name), store text COLLATE "C" NOT NULL REFERENCES stores (name),
  ordered_at timestamptz NOT NULL, next_at timestamptz NOT NULL, deleted_at timestamptz, -- asked next; the first delete that succeeded
  refused text CHECK (refused IN ('locked', 'denied', 'failed')),        -- the last answer, when it was no success
  closed_at timestamptz, ended text CHECK (ended IN ('deleted', 'store destroyed')),
  PRIMARY KEY (name, store), CHECK ((closed_at IS NULL) = (ended IS NULL))
);
CREATE INDEX orders_open ON orders (store, next_at, name) WHERE closed_at IS NULL;
```

| Index | The query that needs it |
| --- | --- |
| `files` key | a file by name; the names in the range of a listing's page; filling a new store; "never used again" |
| `files_reserved`, `files_repair` | reserved rows whose time and further wait have passed; the claims for a repair that a store still holds |
| `marks` key | the marks of one file in every store: to read it, to find the good copy, to order it. With the store: `State.Get` and `State.Put` |
| `marks_open`, `marks_due` | a pass: what is not there, gone, damaged or to be looked at, the oldest first, and the age of the oldest file that is not outside; what is due to be read back, the longest unread first |
| `orders` key, `orders_open` | whether a file has an order left; the open orders of a store that are due |

**"Paused" is not in the tables:** it is the host's. The rows of `marks` that exist from the start make "nothing to do" an empty range of an index, and not a search through all files; a store that is added later must be filled. When a file is done its hashes are removed, and name, size and dates stay **(Q9)**.

## 2. The transactions

- **Whose.** `Reserve`, `Record`, `Order` and `Retire` run in the host's (`pgx.Tx`). All others are short ones of the library's own. None is open while a store is called.
- **Isolation: READ COMMITTED, everywhere,** because a statement after a lock must see what its last holder committed. The calls in the host's transaction refuse another one with `ErrIsolation` **(Q12)**.
- **Locks in one order:** `gate`, `stores`, `files` by name, then `marks` and `orders`. A host calls the library **last** in its transaction, so that its own rows always come before ours. A deadlock that it makes all the same is PostgreSQL's `40P01`: it runs its transaction again.
- **The clock is the database's:** `clock_timestamp()` in the host's transaction, which may have begun long ago, and `now()` in the library's own. Only the dates in `marks` are of the host's clock (`copies.Options.Now`), and are compared only with it.
- **Durability.** Every call that writes raises `synchronous_commit` to `on` for its transaction when it is `off` or `local`: an order that a crash forgets after the bytes are gone is the worst case. `fsync` off is refused at the start, as in [`store/postgres`](../../store/postgres/docs/design.md). **A crash** before a commit leaves what was there before; below is only what more there is to say.

**Reserve** (host's, committed **before** the upload starts). One statement takes a free name, or **takes over** a row whose time has passed:

```sql
INSERT INTO files (name, state, size, sha256, piece_bytes, pieces, first_store, claim, claim_until, reserved_at)
SELECT $1, 'reserved', $2, $3, $4, $5, s.name, $7, clock_timestamp() + $8, clock_timestamp() FROM stores s WHERE s.name = $6 AND s.retired_at IS NULL
ON CONFLICT (name) DO UPDATE SET claim = EXCLUDED.claim, claim_until = EXCLUDED.claim_until, first_store = EXCLUDED.first_store
  WHERE files.state = 'reserved' AND files.claim_until <= clock_timestamp() AND files.size = EXCLUDED.size AND files.sha256 = EXCLUDED.sha256
    AND files.piece_bytes = EXCLUDED.piece_bytes AND files.pieces = EXCLUDED.pieces
RETURNING name;
```

No row: a second statement says why. `ErrBusy` (in time: ask later), `ErrRecorded` (use the file that is there), `ErrGone` (ordered or done) and `ErrOther` (another file): take a new name, `ErrStore` (unknown or retired). It locks the file's row; a second caller waits for the commit, then hears `ErrBusy`, or gets the name after a rollback. A crash after the commit leaves a reserved row, to be taken over or given up. After a take over the store may answer `taken`: the uploader compares the copy with its own hash (`Stat` is enough when the store has checked the SHA-256). Right: `Record`. Wrong: `GiveUp`, and a new name.

**Renew** (own). `UPDATE files SET claim_until = now() + $3 WHERE name = $1 AND claim = $2 AND state = 'reserved'`; no row is `ErrLost`. `keep.Upload` renews every third of the lease (2 minutes by default) and **ends the upload** on `ErrLost`, or when two thirds have passed since it **sent** the last renewal that succeeded. It counts from before the sending on its own steady clock, so the row lasts at least as long as it believes. A renewal that is late is good while nobody took the row.

**GiveUp** (own; one name by its claim) and **GiveUpLate** (own; by time):

```sql
SELECT 1 FROM gate WHERE id = 1 FOR SHARE;
SELECT name FROM files WHERE state = 'reserved' AND claim_until < now() - $late ORDER BY claim_until, name LIMIT 100 FOR NO KEY UPDATE SKIP LOCKED;
UPDATE files SET state = 'ordered', ordered_at = now(), claim = NULL, claim_until = NULL WHERE name = ANY($1) AND state = 'reserved';
INSERT INTO orders (name, store, ordered_at, next_at)
SELECT f.name, s.name, now(), now() FROM unnest($1::text[]) AS f(name) CROSS JOIN stores s WHERE s.retired_at IS NULL ON CONFLICT DO NOTHING;
```

`GiveUp` has no second statement, and its `UPDATE` has `AND claim = $2`: no row is `ErrLost`, and no order is made. Every store gets an order, since a take over may have named another first store. Two sweeps skip each other's rows. With no store left, the file is done at once (the last statement of "close an order"; also for `Order`).

**Record** (host's, after the upload, with the message):

```sql
SELECT 1 FROM gate WHERE id = 1 FOR SHARE;
UPDATE files f SET state = 'recorded', recorded_at = clock_timestamp(), claim = NULL, claim_until = NULL FROM stores s
 WHERE f.name = $1 AND f.claim = $2 AND f.state = 'reserved' AND s.name = f.first_store AND s.retired_at IS NULL RETURNING f.recorded_at, f.first_store;
INSERT INTO marks (name, store, recorded_at, put_at) -- $5: the host's clock
SELECT $1, s.name, $3, CASE WHEN s.name = $4 THEN $5::timestamptz END FROM stores s WHERE s.retired_at IS NULL;
```

No row from the `UPDATE` is `ErrLost`, and **the host must roll back.** A row whose time has passed, and that nobody took or gave up, is recorded all the same. Several claims go in one call, sorted by name. A second caller (a take over, a give-up) waits, then finds it recorded. A crash before the commit leaves the reserved row and the object: the next try takes them over.

**Order** (host's, with the removal of its own rows):

```sql
SELECT 1 FROM gate WHERE id = 1 FOR SHARE;
SELECT name, state FROM files WHERE name = ANY($1) ORDER BY name FOR NO KEY UPDATE;
UPDATE files SET state = 'ordered', ordered_at = clock_timestamp(), repair_store = NULL WHERE name = ANY($1) AND state = 'recorded';
DELETE FROM marks WHERE name = ANY($1);
INSERT INTO orders ...; -- as in GiveUp, for the names that were recorded, with clock_timestamp()
```

Ordered or done already is a success, so a second caller waits and then succeeds. An unknown name is `ErrUnknown`, a reserved one `ErrReserved` **(Q17)**. **Every store that is not retired gets an order, with a mark or without:** a copy may be on its way. A running pass learns of it when its next write finds no mark. After the commit the first loop that runs works on it.

**What a pass reads** (own, one statement each, no lock). A page is a view of one moment, and every write checks again. A pass goes on from page to page with a cursor, so files that are stuck in front hold up nothing.

```sql
-- Unfinished, the oldest first, after the cursor ($2, $3).
SELECT f.name, f.size, f.sha256, m.recorded_at, m.put_at, m.found_at, m.bad, m.missing, m.look FROM marks m JOIN files f ON f.name = m.name
 WHERE m.store = $1 AND (m.put_at IS NULL OR m.bad OR m.look) AND (m.recorded_at, m.name) > ($2, $3) AND f.state = 'recorded'
 ORDER BY m.recorded_at, m.name LIMIT $4;
-- Due to be read back: the same columns; $2 is the host's clock less Target.ReadBack. With r = COALESCE(m.found_at, timestamptz '-infinity'):
 WHERE m.store = $1 AND m.put_at IS NOT NULL AND NOT m.bad AND r <= $2 AND (r, m.name) > ($3, $4) AND f.state = 'recorded' ORDER BY r, m.name LIMIT $5;
-- Open orders.
SELECT name FROM orders WHERE store = $1 AND closed_at IS NULL AND next_at <= now() ORDER BY next_at, name LIMIT $2;
-- Between: every file the host knows in a range of names, for FindGone. A name whose order in this store is closed is not "known".
SELECT f.name, f.size, f.sha256, f.state, m.* FROM files f LEFT JOIN marks m ON m.name = f.name AND m.store = $1
 WHERE f.name > $2 AND ($3 = '' OR f.name <= $3) AND (f.state IN ('reserved', 'recorded')
       OR EXISTS (SELECT 1 FROM orders o WHERE o.name = f.name AND o.store = $1 AND o.closed_at IS NULL)) ORDER BY f.name LIMIT $4;
```

**Put a mark** (own, `State.Put`). `UPDATE marks SET put_at = $3, found_at = $4, bad = $5, missing = $6, look = false WHERE store = $1 AND name = $2`. It never inserts: **no row means that the file was ordered to go meanwhile, which is no error,** and the order removes the copy. An `Order` at the same moment waits for it, or makes it wait and find nothing. A crash after the copy and before the mark: the next pass sends again, hears `taken`, compares, and marks. `Look(store, name)` sets `look` on a mark that is put and not bad.

**Close an order** (own, after a delete that succeeded):

```sql
SELECT 1 FROM files WHERE name = $1 FOR NO KEY UPDATE;
UPDATE orders SET deleted_at = COALESCE(deleted_at, now()), next_at = now() + $late, refused = NULL,
       closed_at = CASE WHEN deleted_at <= now() - $late THEN now() END, ended = CASE WHEN deleted_at <= now() - $late THEN 'deleted' END
 WHERE name = $1 AND store = $2 AND closed_at IS NULL;
UPDATE files f SET state = 'done', done_at = now(), sha256 = NULL, pieces = '', piece_bytes = 0
 WHERE f.name = $1 AND f.state = 'ordered' AND NOT EXISTS (SELECT 1 FROM orders o WHERE o.name = f.name AND o.closed_at IS NULL);
```

- **The second delete closes it, `late` after the first (Q2).** The bytes go at the first; the second removes a copy that was still on its way.
- **The lock on the file** lets two stores that close the last two orders at one moment go one after the other. Without it neither sees the other's, and the file is never done.
- **Refused:** `UPDATE orders SET refused = $3, next_at = now() + $retry` (1 hour by default). `locked` waits; `denied` and `failed` wait with an alert. **A crash** between the delete and this: it is deleted again, and what is absent is a success.
- **Reopen,** for names that a listing found and `Between` did not give: it locks the files; for the ordered and done ones it inserts an order for this store, or sets `closed_at`, `ended` and `deleted_at` of the closed one to NULL and `next_at` to `now()`; the files become `ordered`, with `done_at` NULL. It returns the names it knew. The others are the alert `unknown in a store`.

**Take, renew and leave a turn** (own) **(Q4)**. `UPDATE stores SET turn = $2, turn_until = now() + $3 WHERE name = $1 AND retired_at IS NULL AND filled_at IS NOT NULL AND (turn IS NULL OR turn = $2 OR turn_until <= now())`. No row is `ErrHeld` or `ErrStore`. To leave sets both columns to NULL. `Keeper.Hold` renews it as `Upload` renews a claim, and ends the work when it is lost.

**Repair** (own; the steps are in section 5). Two stores that claim one file go one after the other on its row, and the second gets nothing.

```sql
-- claim
UPDATE files f SET repair_store = $1 WHERE f.name = $2 AND f.state = 'recorded'
   AND (f.repair_store = $1 OR (f.repair_store IS NULL AND (f.repair_at IS NULL OR f.repair_at <= now() - $late)))
   AND EXISTS (SELECT 1 FROM marks m WHERE m.name = f.name AND m.store = $1 AND m.bad AND NOT m.missing)
   AND EXISTS (SELECT 1 FROM marks m WHERE m.name = f.name AND m.store <> $1 AND m.put_at IS NOT NULL AND NOT m.bad);
-- permit, right before the delete
UPDATE files f SET repair_at = now() FROM stores s
 WHERE f.name = $2 AND f.state = 'recorded' AND f.repair_store = $1 AND s.name = $1 AND s.turn = $3 AND s.turn_until > now();
-- end; when nothing was deleted, only the last statement. repair_at is never cleared: a delete whose answer was lost may still land.
SELECT 1 FROM files WHERE name = $2 FOR NO KEY UPDATE;
UPDATE marks SET missing = true WHERE name = $2 AND store = $1 AND bad;
UPDATE files SET repair_store = NULL WHERE name = $2 AND repair_store = $1;
```

**AddStore** (own), called for each store at every start; one read when the store is there and filled. Else: (1) lock the gate `FOR UPDATE` and insert the store; a retired name is `ErrRetired`. From this commit `Record` and `Order` make rows for it. (2) In transactions of 5,000 names after `filled_to`: read the names without a lock, take `FOR SHARE` on those files that are `recorded`, in order, insert their marks with `ON CONFLICT DO NOTHING`, set `filled_to`; with no name left, set `filled_at`. After a crash it goes on from `filled_to`; two that fill at once do the same work twice.

**Retire** (host's; the store is destroyed only **after** the commit): (1) lock the gate `FOR UPDATE`, then the store `FOR NO KEY UPDATE`. A turn in time is `ErrHeld`: only a paused store is retired. Retired already is a success. (2) Count the files whose only good copy is there: more than none is `ErrOnlyCopy` with the number, unless `AcceptLoss` is set **(Q6)**. (3) Lock the files with an open order there or a `repair_store` that names it; close those orders as `store destroyed`, clear those repairs, set files with no open order to done. (4) `DELETE FROM marks WHERE store = $1`; set `retired_at`, and the turn to NULL. `Record` and `Order` wait until the host commits: reckoned in seconds for a million marks, not measured.

## 3. The races

| Race | Outcome | What guarantees it |
| --- | --- | --- |
| record against give-up | one wins: the give-up finds no reserved row, or `Record` is `ErrLost` and the host rolls back | the lock on the file's row, and the state in the `WHERE` |
| renew against the row's time | late but not taken: it lives on. Taken over or given up: `ErrLost`, the upload ends, and its `Record` is `ErrLost` too | the same row, and another claim; the uploader stops itself at two thirds of the lease |
| order against a running copy | the copy ends, its mark finds no row, and the delete of the same loop comes after it | an order for every store; one loop; `State.Put` never inserts |
| order against reading back, or against the source of a copy | the reading ends or fails, and no mark comes back | the same. The loop drops an alert about a file that has an order by then |
| order against a new store | the order is made for it, or the file is never copied to it | the gate, and `FOR SHARE` while filling |
| repair against an order | not permitted; a delete that was sent is what the order wants too | the state in the permit |
| two stores repair one file | one waits, also for `late` after the other's delete | `repair_store`, `repair_at` |
| two processes with the loop of one store | `ErrHeld`. One that stalls and loses its turn stops at its next call; what it had sent is one of the next two rows | the turn; the permit asks the database |
| a late copy after a delete | the second delete removes it. Later than `late`: a listing finds it, and the order opens again | two deletes; `Reopen` |
| a late delete after a repair | the new copy is gone and its mark says "put": `FindGone` or `ReadBack` finds it, and it is added again | no other store deletes this file for a repair within `late` |
| retire against an open order | the order first: closed as destroyed. `Retire` first: no order for that store | the gate |
| retire against a running loop, or a repair that reads there | `ErrHeld`; `ErrOnlyCopy`, for the store under repair has no good mark | the turn; the marks |
| the database's clock jumps (another server takes over) | forward: a claim or a turn ends early, as above; a wait of `late` gets shorter by the jump. Backward: things wait longer | `late` is far longer than such a jump; a longer one is not covered |
| a clock of the host differs from the database's | an uploader's: nothing. A loop's: copies are read back too early or late, and `FindGone` skips a file that was just put | an uploader measures a duration and compares no time; dates in `marks` start no deletion |

## 4. The Go API

In `keep`, two interfaces, `Files` and `Reservations`, for what the library reads and writes in the background. Both are safe for use from several goroutines. **Each call also takes a `ctx` first and returns an `error` last,** left out here:

| | Calls |
| --- | --- |
| `Files`: what a pass reads | `Unfinished(store string, after Cursor, limit int) []Kept`, `Due(store string, before time.Time, after Cursor, limit int) []Kept`, `Between(store, after, last string, limit int) []Kept` |
| marks | `copies.State` (a line is a file: `Get` gives no mark or one, and `Put` of more is an error), `File(name string) (f File, good []string)` (a recorded file and the stores whose mark is good), `Look(store, name string)` (also for what `Reader.Failed` hears, but not from within it), `Position(store string) string`, `SetPosition(store, position string)` |
| orders | `OpenOrders(store string, limit int) []string`, `Deleted(store, name string, late time.Duration)`, `Refused(store, name string, r Refusal, retry time.Duration)`, `Reopen(store string, names []string) (known []string)` |
| the turn; repair | `Take(turn Turn, lease time.Duration)` (also renews), `Leave(turn Turn)`; `Repairs(store string, limit int) []Kept` (the claims the store still holds), `ClaimRepair(store, name string, late time.Duration) bool`, `PermitRepair(turn Turn, name string) bool`, `EndRepair(store, name string, deleted bool)` |
| `Reservations` | `Renew(c Claim, lease time.Duration)`, `GiveUp(c Claim)`, `GiveUpLate(late time.Duration) int` |

```go
type (
	Claim   struct { Name string; ID [16]byte }
	Turn    struct { Store string; ID [16]byte }
	Cursor  struct { Time time.Time; Name string }
	Kept    struct { copies.File; Recorded time.Time; Mark copies.Mark; Look bool } // Mark is zero when the copy is not there yet
	Refusal string                                                                  // "locked", "denied", "failed"
)
// Upload runs put while it renews the claim, and ends put's context when the claim is lost.
func Upload(ctx context.Context, r Reservations, c Claim, lease time.Duration, put func(context.Context) error) error
```

`Keeper` is the work on **one** store, each call one bounded batch (100 files; one page for `FindGone`), so an order does not wait behind all copies. It holds a `copies.Copier` with this store as its one target. The source is a `Reader` over the other stores whose mark is good, nearest first; when all say `gone` it answers `copies.ErrAbsent`. `Copy` also calls `LookAgain` for the marks with `look`. In `postgres`:

```go
func Migrate(ctx context.Context, pool *pgxpool.Pool, schema string) error // and Check, with the same parameters
func Script(schema string, from int) (string, error) // the migrations after from, for the host's own tool
func New(o Options) (*DB, error)                     // Options{Pool, Schema}; *DB is keep.Files and keep.Reservations
func (d *DB) Reserve(ctx context.Context, tx pgx.Tx, f keep.File, first string, lease time.Duration) (keep.Claim, error)
func (d *DB) Record(ctx context.Context, tx pgx.Tx, claims ...keep.Claim) error
func (d *DB) Order(ctx context.Context, tx pgx.Tx, names ...string) error
func (d *DB) Retire(ctx context.Context, tx pgx.Tx, store string, o RetireOptions) error // RetireOptions{AcceptLoss bool}
func (d *DB) AddStore(ctx context.Context, store string) error
func (d *DB) OldestMissingIn(ctx context.Context, stores ...string) (time.Time, error) // the oldest file without a good copy in one of them
```

It is a library with no program, for every [installation shape](../../docs/installation-shapes.md) that reaches a PostgreSQL; on Lambda a scheduled call runs one round. `keep` does not import pgx. **The host's loop for one store;** one more loop calls `GiveUpLate`:

```go
k, err := keep.NewKeeper(keep.KeeperOptions{
	Name: "vault", Word: copies.Outside, Store: vault, Delete: vaultDelete, // Delete nil: orders and bad copies wait, with an alert
	From: []keep.Copy{house, spare}, Files: db, ReadBack: 90 * 24 * time.Hour, Late: 12 * time.Hour, Alert: alert,
})
for ctx.Err() == nil {
	run, stop := pauses.Context(ctx, "vault")            // the host's: ended while the store is paused
	err := k.Hold(run, func(ctx context.Context) error { // takes the turn, renews it, ends ctx when it is lost
		return errors.Join(k.Copy(ctx), k.Repair(ctx), k.Delete(ctx), k.ReadBack(ctx), k.FindGone(ctx)) // one after the other
	})
	stop()
	report(err) // keep.ErrHeld: another process has the turn
	wait(ctx, interval)
}
```

**`copies.State` in rows:** `Get` is one row of `marks`, and `put_at` NULL or no row is no mark. `Put` is the `UPDATE` above; with no marks, and for `Forget`, it sets the row back to "not there yet". For **1,000,000 files and three stores** there are 1,000,000 rows in `files` and 3,000,000 in `marks`: with names of 40 bytes about 0.3 GB and 0.9 GB with their indexes, reckoned from the widths of the columns and **not measured**.

| Work | Queries |
| --- | --- |
| a round with nothing to do | for each store 7: the turn, unfinished (for `Copy` and for `Repair`), claims, orders, due, leaving. The five searches each find an empty range of an index. 21 for three stores, and no call to a store. `FindGone` adds one page of the listing and 3 queries |
| the listing of a whole store | 1,000 pages of 1,000 names, 3 queries each (`Position`, `Between`, `SetPosition`) |
| a new file | about 5 in the host's transactions, then 1 `Put` for each other store |
| `copies` given all files each time | 1,000,000 `Get` for each store and pass: never do this |

`Keeper` gives `copies` a state that answers `Get` from the page that was just read, and passes `Put` on; without it a listing asks 1,000,000 times. That is safe because one loop writes the marks of a store, and `Put` only updates.

## 5. Repair

When store X has the delete service: first each claim that X still holds, then each unfinished file whose mark in X is bad and not missing. A held claim whose mark is not bad any more, or that step 1 refuses, is ended, so that it blocks no other store.

| | Step | A crash after it |
| --- | --- | --- |
| 1 | **Claim** the file for X. Refused when no other store has a good mark, another store has the claim, or a delete for a repair was sent within `late`: an alert, and later again | the claim stays, and X's next round goes on with it. It has no time limit: one that ran out could let two stores delete |
| 2 | **Look again** at X (`Copier.LookAgain`) **(Q7)**. Right: the word comes back, end. Gone: it is `missing`, end. No answer: the next round | as after 1 |
| 3 | **Read a good copy to its end, now:** all of it from one store Y with a good mark, against size and SHA-256. Wrong: `Look(Y)`, and the next store. None: an alert, end | as after 1: it is read again |
| 4 | **Permit:** the file is recorded, X has the claim, this process has the turn; `repair_at` is noted | as after 1 |
| 5 | **Delete** in X, with a deadline of one minute. `locked`, `denied`: it stays, with an alert, end; again after `late`. No answer: the next round, from 2 | X has no copy and its mark says bad: step 2 finds it gone |
| 6 | **End:** the mark is `missing`, the claim is free | the next `Copy` adds the file from a good store |

**What stops it from deleting the last good copy:**

- **A mark is never enough.** Another copy was read to its end, in this claim, against the hash that the host recorded. Two stores that differ start nothing.
- **One store at a time.** While X has the claim, Y's copy cannot be deleted for a repair. Without this, two stores with a wrong "bad" could each prove the other good, and both delete **(Q5)**.
- **After the claim** X is `missing`, so it is no proof for Y. When X is filled again, Y first waits for `late`, and then reads X to its end.
- **What stays possible:** Y goes bad by itself between step 3 and the next copy; or a delete lands later than `late` after it was sent, when Y's copy was deleted in a repair of its own. An order deletes every copy: that is what it is for.

## 6. Migrations

- **Files** `migrations/0001_tables.sql`, `0002_….sql`, embedded: plain SQL without the schema's name. The number is the version, without gaps. A released file never changes. The token of an upload in pieces (step 4 of the record) is a column of a later one.
- **`Migrate`** runs `Check` first and does nothing when the tables are right, so a role that may not create tables can start. Else one transaction for all missing versions: `pg_advisory_xact_lock` of the schema's name (as `store/postgres`, with a word of its own), a `lock_timeout` of 10 s, `SET LOCAL search_path`, the version read again under the lock, each file and its row in `versions`. Two that start at once: the second waits and finds nothing to do. A crash leaves the old version whole. **`Script`** is the same as text.
- **A start with other tables is refused** by `Check`, which the host calls before `New`: `ErrOlder` (run `Migrate`), `ErrNewer` (an older program after a newer one), `ErrForeign` (one of our tables without `versions`). Also a server with `fsync` off, a standby, and a database whose encoding is not UTF-8.
- **Forward, and keep the data.** The way back is a backup. A migration leaves the statements of the release before it working, because its processes may still run: first add, and remove a release later **(Q13)**. For the tests: each released version leaves a `testdata/v<n>.sql` with rows in every state; each is migrated to the newest, and every file, mark, order, date and position is read back and compared.

## 7. The tests

Against a real PostgreSQL in a container, as `store/postgres`. "Two connections": one transaction is held open, and the other is seen to wait. "Killed": a process of its own ends with SIGKILL at a named point.

| Test | What it proves |
| --- | --- |
| `TestOneNameIsReservedOnce`, `TestATakeOverWaitsForTheTime` | 20 callers, one claim; before the time `ErrBusy`, after it only the same size and hashes; a done name is `ErrGone` |
| `TestAnUploadEndsWhenItsClaimIsLost`, `TestRecordAgainstGiveUp`, `TestGiveUpWaitsForLate` | taken over, or the database away: `put` ends within two thirds of the lease; two connections, both orders: one wins; a row in time or within `late` is never ordered |
| `TestAFileAndItsMessageAreOneTransaction` | rolled back: neither is there. Killed between upload and commit: a reserved row, and a known object |
| `TestAnOrderNamesEveryStore`, `TestAPutNeverMakesAMark` | also a store without a mark, never a retired one; after an order no mark comes back |
| `TestOrderAgainstARunningCopy`, `TestOrderAgainstReadingBack` | ordered while a store blocks in `Create` or `Open`: the bytes are gone after the round, with no alert |
| `TestTheSecondDeleteRemovesALateCopy`, `TestAnObjectUnderADoneOrderIsDeletedAgain` | a store that ends a cancelled `Create` later: gone after the second delete, and only then done. Later still: found by the listing, ordered and done again; an unknown name stays, with an alert |
| `TestALockedOrderWaits`, `TestTheLastTwoOrdersCloseTogether` | `locked` without an alert, `denied` with one, neither asked before its time; two connections: the file is done |
| `TestOneTurnForAStore` | two processes: one works. Stopped with SIGSTOP before the permit and past its lease, it goes on and deletes nothing |
| `TestRepair`, `TestRepairLooksAgainFirst`, `TestRepairWithoutAGoodCopy` | bad here and good there: right after the next copy. Right after all: kept. No copy that is read right: nothing is deleted |
| `TestRepairKilledAtEachStep`, `TestTwoStoresNeverRepairAtOnce` | after each of the six steps the next process ends it. Both marked bad and both right, 1,000 mixed runs. In both tests there is a good copy at every moment |
| `TestRetire`, `TestAStoreIsAddedWhileFilesComeAndGo` | orders closed as destroyed; refused with a turn or an only copy. Filling killed in the middle: at the end one mark for each recorded file |
| `TestAStuckFileHoldsUpNothing`, `TestARoundWithNothingToDo` | 300 bad ones in front of a good one; 100,000 files: the number of queries, and by `EXPLAIN` the index of each |
| `TestTheStateOfCopies`, `TestAWrongClock` | `copies` runs on these rows as on its memory state; the host's clock a day off gives up, takes over and deletes nothing |
| `TestAcknowledgedIsThereAfterACrash`, `TestOtherIsolationIsRefused` | the server killed: every committed record and order is there; `ErrIsolation`, and nothing written |
| `TestMigrateEachReleasedVersion`, `TestMigrationsDoNotChange`, `TestMigrateAtOnce`, `TestOtherTablesAreRefused` | the data is kept; a released file has its hash; four processes start together; older, newer and foreign tables |

## 8. Open questions

| | The question | Proposal, and why |
| --- | --- | --- |
| Q1 | **`copies` lists the whole store for a new file.** `CopyStore` lists when the marks of a line are empty, as after a lost state. With a line for each file that is every pass with a new one: 1,000 pages for a million names, all in memory | an option of `copies`, `StateKept`: empty marks mean a new file, sent without a listing. `taken` is still read and compared. To be built **before** the loop |
| Q2 | **"So a late copy cannot bring back what a delete just removed" is not true as written.** The loop knows when its call ended, not when the store did: a `PutObject` whose bytes have arrived can end after the caller gave up, or died | delete twice, `late` apart; "done" only then. The other way is the record's: done at the first success, and the listing as the only net. Less code, but "done" is then sometimes wrong |
| Q3 | **No driver says how long a call can still take effect.** The largest time of an upload bounds the arrival of the bytes, not the store's work after it; `Capabilities` says neither | one setting, 12 h by default. Later a field in `Capabilities`, so that a wrong setting is refused |
| Q4 | **"One loop for each store, in one process": the record does not say who holds a host to it.** A rolling update runs two | the turn, a row with a time. It is new beside the record. An advisory lock hangs on one connection, and does not work through a pooler that shares connections |
| Q5 | **The record's repair can delete the last good copy:** two stores repair at once, each with a wrong "bad" (a fault in memory or on the way), and each reads the other as good | the claim, with no time limit, and the wait after it. A store that is paused in the middle holds up the repair of that file elsewhere, with an alert; only that store or `Retire` can end it safely |
| Q6 | **Retiring the store with the only good copy:** the record is silent. And "only a paused one" cannot be checked, because pausing is the host's | refuse with the number of files, unless the host accepts the loss. "Paused" is checked as "nobody has the turn" |
| Q7 | **Is a bad copy read again before it is deleted?** The record goes from "found bad" to deleting | yes: one more reading, against deleting a right copy for one bad moment |
| Q8 | **A store that came back empty floods `FindGone`:** after the last page `copies` asks for all files to the end of the names at once: a million lines in memory, a million questions by name, a million alerts | in `copies`, `Lines` is called again after the last name it gave, until it gives none. Until that is built `Keeper` calls `Between` until the range is complete, for a name that is left out would raise a false `unknown in a store`. To stop after the first 1,000 gone files with one alert would be better still: **not decided here** |
| Q9 | **What is kept of a deleted file?** The record keeps done orders and says nothing of the hash. For an object that was never sealed, the hash says what it was | remove the hashes when it is done; keep name, size and dates |
| Q10 | **A database restored from an older backup forgets orders.** A file whose copy was still locked somewhere is then copied to every store again: **a deleted file comes back** | the library cannot see it. The README says: after a restore start with every store paused, and give the lost orders again from the host's own log. For a host that must prove a deletion this may not be enough: **not solved here** |
| Q11 | **Files from before the library** have no reserved row, and the record, which wants old objects to stay possible, has no call for them | later `Adopt(tx, file, stores)`: recorded, with marks that are put and `look` set, so that each copy is read. **Not in the first version,** unless its first user needs it |
| Q12 | **The isolation of the host's transaction.** Under `REPEATABLE READ` an order could miss a store that was added a moment ago | refuse all but READ COMMITTED. A host that needs more loses "in the same transaction": **is there one?** |
| Q13 | **"A start with other tables is refused" during a rolling update:** an old process that starts again after the migration is refused | yes. Those that run are kept working by "first add, remove a release later" |
| Q14 | **`Differs` is never repaired.** A name that holds other bytes at the first copy gets no mark, so it is not "a copy found bad"; and it is read on both sides in every pass | it stays, with its alert, as "never because two stores differ" asks. `Keeper` tries a stuck file again only after the retry time, kept in memory |
| Q15 | **`copies.Report` asks for each file in each store:** 3,000,000 queries here | not for these files: `OldestMissingIn` is one look at an index for each store, and `File` says one file |
| Q16 | **A store without the delete service, or one that only adds,** never closes an order, so the file is never done | right, and it must be seen: an alert at each retry. The host mounts the service for a while, or retires the store. Removing a copy by hand closes nothing |
| Q17 | **An order for a file that is still being uploaded** | `ErrReserved`: the record never deletes a row in time. The host gives it up with its claim, or waits |
| Q18 | **"Starts no timer"** against renewing claims and turns | the timers live as long as the call (`Upload`, `Hold`), as those of `Reader`; `keep`'s package comment allows that |
