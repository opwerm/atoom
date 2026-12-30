# The state of large files in the host's database, version 1

The design of `atoom.id/largefile/postgres` and of what [`keep`](../keep/README.md) still needs, for step 3 of [record 0093](../../docs/decisions/0093-large-files-are-a-port-of-their-own.md). **Built and tested against PostgreSQL** ([what was built](../../docs/decisions/0093-large-files-are-a-port-of-their-own.md#built-in-step-3-the-state)); the SQL on this page shows its shape, and the one that runs is in [`postgres`](../postgres/db.go). **(Q1)** and so on point to [the open questions](#9-open-questions), whose proposals the text follows; all are settled so for version 1. **In version 1** files are reserved, recorded and adopted; copied to several stores, read back and looked for; and a bad copy is replaced when the same bytes come in again. **Nothing is deleted for good** ([left for later](#8-left-for-later)). It fits a host with one store, and one whose names are made from the content, so that a file always has the same name and the same bytes. It assumes the delete service of the port, which only `Replace` uses, and three changes of `copies`: `StateKept` (no marks mean a new file, not a lost state), `Lines` in batches, and one alert for a store that lost much. A **mark** is what is known of a file in one store. **Late** is a setting, one hour by default: the longest time after which a delete that got no answer can still take effect **(Q3)**.

## 1. The tables

In a PostgreSQL schema of their own, which the host names. Names have the collation `C`, byte by byte, as `copies` compares them. A file goes from nothing to `reserved` to `recorded`, or straight to `recorded`; giving up removes a reserved row.

```sql
CREATE TABLE versions (version integer PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT now());
-- One row, only to be locked: FOR SHARE by whoever makes a mark for each store, FOR UPDATE by whoever adds a store.
CREATE TABLE gate (id smallint PRIMARY KEY CHECK (id = 1)); INSERT INTO gate VALUES (1);
CREATE TABLE stores (
  name text COLLATE "C" PRIMARY KEY CHECK (octet_length(name) BETWEEN 1 AND 63),
  filled_to text COLLATE "C" NOT NULL DEFAULT '', filled_at timestamptz,  -- how far AddStore came with older files, and when it ended
  position text NOT NULL DEFAULT '', unknown bigint NOT NULL DEFAULT 0    -- where FindGone came to, and what it counted on the way
);
CREATE TABLE files (
  name text COLLATE "C" PRIMARY KEY CHECK (octet_length(name) BETWEEN 1 AND 1024),
  state text NOT NULL CHECK (state IN ('reserved', 'recorded')), reserved_at timestamptz, recorded_at timestamptz,
  size bigint NOT NULL CHECK (size >= 0), sha256 bytea NOT NULL CHECK (octet_length(sha256) = 32),
  piece_bytes bigint NOT NULL CHECK (piece_bytes >= 0), pieces bytea NOT NULL, -- 32 octets a piece, joined; empty: recorded without
  CHECK ((state = 'recorded') = (recorded_at IS NOT NULL)), CHECK (state = 'recorded' OR reserved_at IS NOT NULL),
  CHECK (octet_length(pieces) = 0 OR (size > 0 AND piece_bytes > 0 AND octet_length(pieces) = 32 * ((size - 1) / piece_bytes + 1)))
);
CREATE INDEX files_reserved ON files (reserved_at, name) WHERE state = 'reserved';
-- One row for each recorded file and each store, made with the record: put_at NULL is "not there yet".
CREATE TABLE marks (
  name text COLLATE "C" NOT NULL REFERENCES files (name), store text COLLATE "C" NOT NULL REFERENCES stores (name),
  recorded_at timestamptz NOT NULL,                                       -- that of the file, for the index
  put_at timestamptz, found_at timestamptz, bad boolean NOT NULL DEFAULT false, missing boolean NOT NULL DEFAULT false, -- copies.Mark
  read_from timestamptz NOT NULL DEFAULT '-infinity',                     -- from when the time to the next reading counts
  look boolean NOT NULL DEFAULT false, rev bigint NOT NULL DEFAULT 0,     -- somebody saw it fail: read it soon; raised by each change
  delete_id uuid, delete_at timestamptz,                                  -- a delete that was sent and has no answer
  PRIMARY KEY (name, store), CHECK (bad OR NOT missing), CHECK ((delete_id IS NULL) = (delete_at IS NULL)),
  CHECK (put_at IS NOT NULL OR (found_at IS NULL AND NOT bad AND NOT look AND delete_at IS NULL))
);
CREATE INDEX marks_open ON marks (store, recorded_at, name) WHERE put_at IS NULL OR bad OR look;
CREATE INDEX marks_due ON marks (store, read_from, name) WHERE put_at IS NOT NULL AND NOT bad;
```

**What needs each index.** The key of `files`: a file by name, the names of a listing's page, filling a new store. `files_reserved`: `Reserved`. The key of `marks`: one mark, or those of one file in every store. `marks_open`: a pass, and the age of the oldest file without a good copy in a store. `marks_due`: what is due to be read back, the longest waiting first.

## 2. The transactions

- **Whose.** `Reserve`, `Record` and `Adopt` run in the host's (`pgx.Tx`), at **READ COMMITTED**; another isolation is refused with `ErrIsolation`. All others are short ones of the library's own. None is open while a store is called.
- **Locks in one order:** `gate`, `files` by name, `marks`. A host calls the library last in its transaction. A deadlock that it makes all the same is `40P01`, and it runs its transaction again.
- **Clocks.** The database's for `reserved_at`, `recorded_at` and `delete_at`: `clock_timestamp()` in the host's transaction, `now()` in our own. The host's (`copies.Options.Now`) for `put_at`, `found_at` and `read_from`, which are compared only with it. None of the three is written later than the database's clock: a host's clock that is ahead would put off every later look, and a date that is too early only costs one more.
- **Durability.** Every write raises `synchronous_commit` to `on` for its transaction when it is `off` or `local`. `fsync` off is refused at the start, as in [`store/postgres`](../../store/postgres/docs/design.md). A crash before a commit leaves what was there before; below is only what more there is to say.

**Reserve** (host's, committed **before** the upload), so that an object is known before it is there:

```sql
INSERT INTO files (name, state, size, sha256, piece_bytes, pieces, reserved_at) VALUES ($1, 'reserved', $2, $3, $4, $5, clock_timestamp())
ON CONFLICT (name) DO UPDATE SET reserved_at = EXCLUDED.reserved_at -- and the piece hashes, as Record does below
  WHERE files.state = 'reserved' AND files.size = EXCLUDED.size AND files.sha256 = EXCLUDED.sha256 RETURNING name;
SELECT f.state, f.size, f.sha256, m.store FROM files f LEFT JOIN marks m ON m.name = f.name AND m.bad WHERE f.name = $1; -- when no row came
```

A row that is reserved already is a success: two uploads of the same bytes may run at once, and the store lets one win. **A reserved row has no time limit and nothing renews it (Q2).** **Recorded with the same bytes** is `*RecordedError{Damaged}`, with the stores whose copy is bad or missing. None: there is nothing to send. Else the host calls `Replace` for each, with the bytes in its hand. Another size or hash is `ErrOther`: for a name made from the content, a fault of the host. A second caller waits for the first to commit. A crash after the commit leaves a reserved row, for the next try or for `GiveUp`. **Upload** (`keep.Upload`, no transaction): `Put`; on `taken` it reads the copy to its end and compares (`Stat` is enough when the store checked the SHA-256). The same bytes: a success. Other bytes: `ErrDiffers`, and nothing is changed **(Q5)**. No answer: an error; the next try puts it, or hears `taken`.

**Reserved, GiveUp** (own). `Reserved` lists the reserved rows with their dates, the longest reserved first, in pages after `(reserved_at, name)`. `GiveUp` frees one name: `DELETE FROM files WHERE name = $1 AND state = 'reserved'`. No call gives up by age, and the library never calls `GiveUp` itself: the host or a person decides about each name. The name is free again, **and nothing is sent to the store.** An upload that still runs can land later, whole or not at all, because the driver checks size and hash. **Nobody tries again:** an object that nobody knows, and `FindGone` counts it. **The same file comes again:** `Reserve`, `taken`, compared, `Record`. **Beside a new upload of the name:** the store lets one win; the other hears `taken`, or a failure and tries again, and compares: both brought the same bytes. **Its own uploader calls `Record` after all:** recorded, because `Record` needs no reserved row.

**Record** (host's, after the upload, with the message) and **Adopt** (host's, for files that are in a store already) are the same SQL, over arrays:

```sql
SELECT 1 FROM gate WHERE id = 1 FOR SHARE;
INSERT INTO files (name, state, size, sha256, piece_bytes, pieces, recorded_at)
SELECT n, 'recorded', s, h, b, p, clock_timestamp() FROM unnest($1::text[], $2::bigint[], $3::bytea[], $4::bigint[], $5::bytea[]) AS t(n, s, h, b, p) ORDER BY n
ON CONFLICT (name) DO UPDATE SET state = 'recorded', recorded_at = EXCLUDED.recorded_at,
    piece_bytes = CASE WHEN octet_length(EXCLUDED.pieces) > 0 THEN EXCLUDED.piece_bytes ELSE files.piece_bytes END,  -- the hashes
    pieces = CASE WHEN octet_length(EXCLUDED.pieces) > 0 THEN EXCLUDED.pieces ELSE files.pieces END                  -- that Record brings
  WHERE files.state = 'reserved' AND files.size = EXCLUDED.size AND files.sha256 = EXCLUDED.sha256;
SELECT t.n FROM unnest($1::text[], $2::bigint[], $3::bytea[]) AS t(n, s, h) JOIN files f ON f.name = n AND f.size = s AND f.sha256 = h; -- those that fit
INSERT INTO marks (name, store, recorded_at, put_at, read_from) -- $6: the store, $7: the host's clock, $8: spread (0 for Record), $9: how many files
SELECT f.name, s.name, f.recorded_at, CASE WHEN s.name = $6 THEN $7::timestamptz END, CASE WHEN s.name = $6 AND $8 > interval '0'
         THEN $7 - $8 + $8 * (row_number() OVER (PARTITION BY s.name ORDER BY f.name)::float8 / $9) ELSE '-infinity' END
  FROM files f CROSS JOIN stores s WHERE f.name = ANY($1)
ON CONFLICT (name, store) DO UPDATE SET put_at = EXCLUDED.put_at, read_from = EXCLUDED.read_from, rev = marks.rev + 1
  WHERE marks.put_at IS NULL AND EXCLUDED.put_at IS NOT NULL;
```

- **A name that the statement did not return** is `*keep.OtherError` with those names (`errors.Is` finds `ErrOther` in it), and **the host must roll back.** The files that fit are marked first, so that a host that commits all the same has no recorded file without a mark.
- **A file's name is a path of the port** (`largefile.ValidPath`), refused before any SQL: a name that no store can hold would be recorded and never asked for.
- What is recorded already with the same bytes is a success, and its marks stay as they are: so a batch may be given twice, for example after a crash.
- **A name that comes twice in one batch** is written once, since a statement cannot write a row twice: with the same size and hash, the one that brings piece hashes; else `ErrOther`, before any SQL.
- **Piece hashes that `Record` brings** are kept with their piece size, also over others of the reserved row; with none, those of the row stay.
- **Adopt spreads the reading back.** The marks are put and never read, and an empty `found_at` says so. `read_from` is a date in the past, another one for each file, so that each batch comes due evenly from now until `spread` from now; the host gives its `ReadBack` time. A date from which the time counts, and not a due date, follows a changed `ReadBack` at once. **It costs** 8 octets in each mark. 500,000 files in 90 days are 5,600 readings a day, 230 an hour; a round reads at most 100, so rounds must come at least every 25 minutes.
- **Adopt asks no store.** The first whole listing after it finds what is not there or has another size, with nothing read. A batch of 5,000 takes these four statements: 100 batches for 500,000 files. A new file that is recorded is due at once, as `copies` has it: the next round reads it back.

**AddStore** (own), at every start for each store; one read when it is there and filled. Else (1) lock the gate `FOR UPDATE` and insert the store: from this commit `Record` makes marks for it; (2) in transactions of 5,000 names after `filled_to`, insert the marks of recorded files with `ON CONFLICT DO NOTHING` and set `filled_to`; with no name left, set `filled_at`. Each batch locks the store's row `FOR NO KEY UPDATE`: a new mark of the store takes a key share lock on that row, which `FOR UPDATE` would block. A crash goes on from `filled_to`. Because of the gate, no `Record` that did not see the store commits after the filling began. A transaction of `AddStore` that the server ends for a deadlock or a failure of serialization (`40P01`, `40001`) is run again, five times in all: a host that writes several of one batch may run against the fill in the other order.

**What a pass reads** (own, one statement each, no lock), in pages with a cursor, so that files which are stuck in front hold up nothing:

```sql
-- Unfinished; `wait` is what is left of `late` for a delete without an answer. Copy leaves out those that wait.
SELECT f.name, f.size, f.sha256, m.*, GREATEST(m.delete_at + $late - now(), interval '0') AS wait FROM marks m JOIN files f ON f.name = m.name
 WHERE m.store = $1 AND (m.put_at IS NULL OR m.bad OR m.look) AND (m.recorded_at, m.name) > ($2, $3) ORDER BY m.recorded_at, m.name LIMIT $4;
-- Due: the same columns; $2 is the host's clock less ReadBack.
 WHERE m.store = $1 AND m.put_at IS NOT NULL AND NOT m.bad AND m.read_from <= $2 AND (m.read_from, m.name) > ($3, $4) ORDER BY m.read_from, m.name LIMIT $5;
-- Between: every file the host knows in a range of names, the reserved ones too. Without a last name, the two bounds by $3 are left out.
SELECT f.name, f.size, f.sha256, m.* FROM files f LEFT JOIN marks m ON m.name = f.name AND m.store = $1 AND m.name > $2 AND m.name <= $3
 WHERE f.name > $2 AND f.name <= $3 ORDER BY f.name LIMIT $4;
```

`Between` is two statements, with and without the last name: a plan made for any value of `$3 = '' OR` would not stop at it. The bounds are said for the marks too, else a plan that joins two ordered lists reads the marks from the first name. The zero cursor of `Due` stands for `-infinity`, not for the zero time: a copy that was put and never read counts from before every time, and the zero time would leave it out.

**PutMark, Permit, Answered** (own). A finding counts only when nobody changed the mark since it was read, which is before the store was asked:

```sql
UPDATE marks SET put_at = $3, found_at = $4, bad = $5, missing = $6, read_from = COALESCE($4, timestamptz '-infinity'), look = false, rev = rev + 1,
  delete_id = CASE WHEN delete_at > now() - $late THEN delete_id END, delete_at = CASE WHEN delete_at > now() - $late THEN delete_at END -- old: forgotten
 WHERE name = $1 AND store = $2 AND rev = $7; -- PutMark
UPDATE marks SET delete_id = $4, delete_at = now(), rev = rev + 1
 WHERE name = $1 AND store = $2 AND rev = $3 AND bad AND NOT missing AND (delete_at IS NULL OR delete_at <= now() - $late); -- Permit
UPDATE marks SET bad = bad OR $4, missing = missing OR $4, delete_id = NULL, delete_at = NULL, rev = rev + 1
 WHERE name = $1 AND store = $2 AND delete_id = $3; -- Answered: bad too, since a reading after the permit may have found the copy good
UPDATE marks SET look = true, rev = rev + 1 WHERE name = $1 AND store = $2 AND put_at IS NOT NULL AND NOT missing AND NOT look; -- Look
```

`PutMark` writes `LEAST(date, clock_timestamp())` for the three dates. A write that goes on after the caller gave up (`PutMark`, `Answered`) has ten seconds; a finding that could not be written is an error, and is found again. The `id` goes to the server as `pgtype.UUID`, so that every mode of pgx can send it. No row from `PutMark`: the finding is old and is dropped, with its alert. Without `rev`, a reading of the old bad copy that ends late would write "bad" over a copy that was just replaced. An answer that comes after its note was forgotten changes nothing. `Look` asks only for a copy that is there and not asked for yet, and raises `rev`, so that a reading that began before it does not take the request back. **FindGone** (own): `UPDATE stores SET position = $3, unknown = $4 WHERE name = $1 AND position = $2`, after each page. Position and count change together, so a crash repeats a page and counts nothing twice. A listing of one page leaves the position at `''`, so two processes that list it at once both move it "from where it was", and both can raise the alert about unknown names. `Keeper` counts the `unknown in a store` of `copies`, and at the end of a listing raises **one alert with the number** when it is not 0. `Keeper.Unknown` lists the names: a new walk through the listing, each page asked against `files`, so what was recorded meanwhile is not in it. A copy that was put after the listing began is not judged by that listing at all: it may have been replaced since. **A size in the listing alone marks nothing:** the page may be older than the copy also when the host's clock says otherwise, so a size that differs is asked for by name, and that answer is judged, also the answer that the copy is gone. **A failing store:** at 100 failed questions, or 3 with no answer, the call stops and returns where it came to, so names that always fail do not hold the listing.

## 3. Replace

`Replace(ctx, name, open)`: here are good bytes for a recorded file whose copy in this store is bad or missing. With one store there is no second good copy, so **from the delete until the upload has ended the host's bytes are the only ones: they lie in a file, synced, until `Replace` returns nil (Q1).**

| | Step | A crash after it, and what the next call finds |
| --- | --- | --- |
| 1 | **Check the new bytes** to their end against the size and the SHA-256 of the *record*. Wrong: `ErrDigest`, end | nothing was changed |
| 2 | **Read the mark** with its `rev`. A delete has no answer, and `late` has not passed: `*WaitError{For}`, end | nothing was changed |
| 3 | **Read the copy again,** all of it. Right: marked good with a new date, end: it was bad for a moment only. Gone: marked missing, go to 6. Wrong: marked bad. No answer, or a stream that breaks, is never "bad": an error, end. **The mark was changed meanwhile** (`PutMark` finds another `rev`): from 2 again, also when the copy is gone, for a delete of somebody else may be on its way | the mark says what was found |
| 4 | **Read the mark again,** for the `rev` as step 3 left it, **read the copy a second time,** writing nothing (right after all: from 2 again), and **permit** with that `rev`. No row: somebody changed the mark. From 2 again, three times, then `ErrBusy` | the bad copy is there, with the note of a delete that was not sent: `WaitError` until `late` has passed, then from 3 |
| 5 | **Delete,** with a deadline of one minute that began *before* the permit and is checked again before sending, by the time of day: the clock that Go measures durations with stands still while a machine is suspended. Success: `Answered`, missing. `locked` or `rule`: `Answered`, the bad copy stays, an error. **No answer: the note stays, `WaitError`** | not noted: the same wait. Noted: the mark is missing, and the next call uploads at once |
| 6 | **Upload** the new bytes, as `Upload` above | nothing is there, or the whole file: `taken`, and the same bytes |
| 7 | **Mark:** put, not bad, not missing, due at once | the copy is good and the mark says missing: the next call or the next round marks it |

- **Upload only when no delete can still land:** each delete that was sent has answered, or `late` has passed. So the note is written before the delete, and every other process waits for it too.
- **A copy is deleted only when this call read it wrong twice:** in step 3 and in step 4. What the mark said before does not count, for it may be of a copy that was there before: a process that ends after step 6 leaves a mark that says bad over a good copy. The second reading is after the `rev` of the permit was taken, so a copy that was replaced and read meanwhile refuses the permit. Two wrong readings of a right copy do delete it, and the same bytes come back in step 6.
- **`late`** is `Options.Late`: one hour unless the host says otherwise, never below `keep.MinLate` (10 minutes, well over the delete's one), and the same in every process of one schema. A longer one is the safe side.
- **With no delete service** a missing copy can be uploaded, and a bad one is `ErrNoDelete` and stays.
- **Missing copies in a round:** when another store has a good copy, `Copy` adds it from there. When none has, `Copy` asks the store for the name. It is there (a crash after step 6): read and marked. It is not: it waits for `Replace`, with no alert "source missing".
- **Other bytes under the name** where another store has a good copy: the store does not take the copy (`differs`), and `Copy` then reads what is there once against the record and marks it bad, so that it comes to `Replace`. Never because two stores differ.
- **An alert is said again.** A process may end between writing a finding and saying it. So, as in `blob/copies`, each round of `Copy` that passes a bad copy says `bad in a copy` again, also one whose delete is waited for, and a missing one that no other store gives. A host also watches `OldestMissingIn`.
- **What stays possible:** a delete that lands more than `late` after it was sent, for example one from a machine that was suspended at that moment. The next listing finds the copy gone, and the same bytes must come in once more. **The same when the store loses a bad copy by itself between its last reading and the arrival of its delete,** and an upload comes in between that asks no list (a host's `keep.Upload` of a name it reserved before the file was recorded, or did not reserve): the delete then takes good bytes.

## 4. The races

| Race | Outcome | What guarantees it |
| --- | --- | --- |
| two uploads of one name; record against give-up; `Adopt` against an upload | recorded once, and each caller of `Record` hears a success | the store writes a name once; `Record` needs no reserved row |
| record against a new store | the file has a mark there | the gate |
| two `Replace` of one file at once | one gets the permit; the other starts again and finds "wait", "missing" or "right". Both may upload: one wins, the other compares | `rev` in the permit |
| one of them stalls | after reading the copy: its finding or its permit meets another `rev`, and it deletes and uploads nothing. After the permit: the others wait for `late`, and when it wakes its deadline has passed | `rev`; the note and the deadline |
| `Replace` against `ReadBack`, `FindGone` or `Copy` | an old finding is dropped; nothing is added while a delete has no answer | `rev`; `wait` |
| two loops of one store | double work; each finding counts once, and the listing goes on from one of them | `rev`; the position in the `WHERE`; a name is written once |
| a clock of the host differs from the database's; the database's jumps forward | read back too early or late; the wait after a lost answer is shorter by the jump, which is **not covered** beyond `late` | the database alone measures `late` |

**There is no turn for a store,** a lease that lets one process work on it. It protected deletes in a loop. Now a loop only reads and creates: the store writes a name once, and `rev` drops an old finding. The one delete is guarded in its own row. What a turn would still save is double work, so it is out, and comes back with the first loop that deletes.

## 5. The Go API

In `keep`, the interface `Files`, for what runs in the background. Each call also takes a `ctx` first and returns an `error` last, left out here: `Unfinished(store string, after Cursor, limit int) []Kept`, `Due(store string, before time.Time, after Cursor, limit int) []Kept`, `Between(store, after, last string, limit int) []Kept`, `File(name string) (f File, good []string)` (with the stores whose mark is good), `Mark(store, name string) Kept`, `PutMark(store, name string, m copies.Mark, rev int64) (ok bool)`, `Look(store, name string)`, `Listing(store string) (position string, unknown int64)`, `SetListing(store, old, position string, unknown int64) (ok bool)`, `Known(names []string) []string`, `Permit(store, name string, rev int64, id [16]byte) (ok bool)`, `Answered(store, name string, id [16]byte, deleted bool)`. `Cursor` is a time and a name; `Kept` is a `copies.File` with `Recorded`, `Mark` (zero: not there yet), `Look`, `Rev` and `Wait`.

A `Keeper` is the work on one store: its client, the delete client or nil, the other stores to copy from, `ReadBack`, `Files`, and an alert callback with a count. For each call about a file it makes a `copies.Copier` with this one target, with a state that answers `Get` from the page just read and sends `Put` to `PutMark`: no call waits for the file of another, and only the store's speed (`BytesPerSecond`, one limit) is shared. It starts no timer. Its calls are `Copy(ctx)` (100 files; also the marks with `look`), `ReadBack(ctx)` (100), `FindGone(ctx)` (one page, and at most 10 calls of `Between`: a page of few names over very many files takes several calls, and the position then says up to which name of the page it came; a name whose question fails is returned as an error and does not stop the listing), `Unknown(ctx, each func(copies.Entry) error)` and `Replace(ctx, name, open)`. In `postgres`, where `*DB` is `keep.Files`:

```go
func Migrate(ctx context.Context, pool *pgxpool.Pool, schema string) error // and Check, with the same parameters
func Script(schema string, from int) (string, error)                       // the same SQL, for the host's own tool
func New(o Options) (*DB, error)                                           // Options{Pool, Schema, Late}
func (d *DB) Reserve(ctx context.Context, tx pgx.Tx, f keep.File) error
func (d *DB) Record(ctx context.Context, tx pgx.Tx, store string, files ...keep.File) error
func (d *DB) Adopt(ctx context.Context, tx pgx.Tx, store string, spread time.Duration, files []keep.File) error
func (d *DB) Reserved(ctx context.Context, after keep.Cursor, limit int) ([]Reservation, error) // name, size, SHA-256 and since when
func (d *DB) GiveUp(ctx context.Context, name string) (freed bool, err error)
func (d *DB) AddStore(ctx context.Context, store string) error
func (d *DB) OldestMissingIn(ctx context.Context, stores ...string) (time.Time, error)

// The host. A file comes in, and its bytes lie in a synced file that open reads.
var there *keep.RecordedError
switch err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return db.Reserve(ctx, tx, f) }); {
case errors.As(err, &there): // the file is known: only a damaged copy needs these bytes
	for _, store := range there.Damaged {
		failed(store, keepers[store].Replace(ctx, f.Path, open)) // *keep.WaitError: keep the bytes, and call again
	}
	report(saveMessage(ctx)) // the message is new all the same: it goes into the host's own table
case err != nil:
	return err // keep.ErrOther, a deadlock, a lost connection: nothing is reserved, so upload nothing, and try again later
default:
	failed("vault", keep.Upload(ctx, vault, f, open)) // when nil, in the message's transaction: db.Record(ctx, tx, "vault", f)
}
for run.Err() == nil { // the loop of one store; pausing it ends run
	report(errors.Join(k.Copy(run), k.ReadBack(run), k.FindGone(run)))
	wait(run, interval)
}
```

**What it costs.** 500,000 files in one store are 500,000 rows in each of two tables, about 0.3 GB with the indexes for names of 40 octets: reckoned from the widths of the columns, **not measured**. A round with nothing to do is 2 queries that find an empty range of an index, and one page of the listing with 3 more. A whole listing is 500 pages. A second store doubles the marks.

## 6. Migrations

- `migrations/0001_tables.sql` and on, embedded: plain SQL without the schema's name; the number is the version. **`Migrate`** does nothing when `Check` is content, so a role that may not create tables can start. Else one transaction: `pg_advisory_xact_lock` of the schema's name, a `lock_timeout` of 10 s, `SET LOCAL search_path`, the version read again, each missing file and its row in `versions`. A second one waits and finds nothing to do. A crash leaves the old version whole.
- **`Check` refuses other tables:** `ErrOlder` (run `Migrate`), `ErrNewer`, `ErrForeign` (one of our tables without `versions`); also `fsync` off, a standby, and an encoding other than UTF-8.
- **Forward, and keep the data.** A released file never changes. A migration leaves the statements of the release before it working: first add, and remove a release later. Each released version leaves a `testdata/v<n>.sql` with rows in every state; the tests migrate each to the newest and compare all of it.

## 7. The tests

Against a real PostgreSQL in a container, as `store/postgres`. "Killed" is a process of its own that ends with SIGKILL at a named point. Beside those below: `TestAcknowledgedIsThereAfterACrash`, `TestOtherIsolationIsRefused`, `TestMigrateEachReleasedVersion`, `TestMigrateAtOnce`, `TestOtherTablesAreRefused`.

| Test | What it proves |
| --- | --- |
| `TestAFileAndItsMessageAreOneTransaction`, `TestReserveSaysWhatIsDamaged` | rolled back: neither is there; killed between upload and commit: the next try records it. A damaged store is named; other bytes: `ErrOther` |
| `TestAReservedNameHasNoTimeLimit` | a row reserved a year ago is listed first, is still there after every call of the library, is taken over by the same bytes and refuses others until `GiveUp` |
| `TestAGivenUpUploadLandsLater` | alone, and beside a new upload: recorded once with the right bytes; never recorded: counted as unknown |
| `TestAdopt`, `TestAdoptIsSpread` | a batch twice, with uploads beside it; `found_at` is empty; none is due at once, and in each tenth of the time a tenth |
| `TestARandomHistory` | fixed seeds, loops, hosts and faults of the stores and of the list at once: the two rules of the stores hold all the time, and at the end every recorded file is right in each store |
| `TestEveryCallInEveryModeOfPgx`, `TestAPageInTheMiddleReadsThePageOnly`, `TestNoDateIsAheadOfTheDatabase`, `TestAHostThatCommitsAfterErrOther`, `TestAddStoreAfterADeadlock` | what their names say |
| `TestReplace` | bad: replaced; missing: uploaded; right after all: kept; no answer to the reading: nothing deleted; wrong new bytes: nothing touched |
| `TestReplaceKilledAtEachStep`, `TestADeleteWithoutAnAnswerLandsLater` | after each step the next call ends it with the right bytes. A store that deletes just before `late` ends: the new copy is there afterwards |
| `TestReplaceTwiceAtOnce`, `TestAnOldFindingIsDropped` | two processes, one stopped with SIGSTOP after step 3 or 4 until the other is done: the good copy is never deleted. A late reading of the bad copy changes no mark |
| `TestTwoLoopsOfOneStore`, `TestUnknownIsOneAlert` | the marks and the count are those of one loop; 1,000 unknown objects: one alert with 1,000, also when killed in the middle, and `Unknown` gives the names |
| `TestAStoreIsAddedWhileFilesCome`, `TestARoundWithNothingToDo`, `TestAStuckFileHoldsUpNothing` | killed while filling: one mark for each file and store; the number of queries, and by `EXPLAIN` the index of each; 300 bad ones in front of a new one |

## 8. Left for later

Version 1 blocks none of these: each adds columns, tables or values of `state` in a later migration.

- **Deletion for good** needs an order for each store. A copy on its way can land after the delete, so one delete is not enough for "done". A database restored from an older backup forgets orders, and a copy that was still locked then brings the file back. "A name is never used again" cannot hold for names made from the content. A running upload must be safe from an order, so its reserved row needs a claim with a time again.
- **A loop that deletes** needs one process for each store, and nothing holds a host to that today: the turn. **Repair from another store:** two stores with a wrong "bad" could each prove the other good, and both delete. It needs one claim for the whole file; the permit of version 1 is for one store.
- **Retiring a store** must refuse, or be told, when the only good copy of a file is there. **Upload in pieces** has its token in the reserved row ([version 2](parts-design.md#where-the-token-lies)).

## 9. Open questions

| | The question | Proposal, and why |
| --- | --- | --- |
| Q1 | **Between delete and upload the host's bytes are the only copy.** If its disk dies then, and the old copy was right after all, a good file is lost | the rule above: a synced file until nil. The other way, the new bytes under a second name in the store first, is safe also then, but needs names, listing and removal of such objects. Only for a host that cannot get the bytes again |
| Q2 | **No claim, no renewal and no "ask again later" for a reserved row,** unlike section 7 of the record | leave them out: with no deletes they only save a second upload of the same bytes. **Settled, 2026-12-29, the owner's decision;** the record is changed |
| Q3 | **How long can a delete without an answer still land?** No driver says it. Meanwhile the file may be missing, and the host must keep the bytes | one hour: a delete has no body, and a deadline of one minute. A choice, **not a measurement** |
| Q4 | **"Success" of `Delete` must mean that no attempt is still on its way.** An S3 client that tries again by itself can succeed with the second attempt while the first still travels | a rule of the port for the delete service: one attempt for each call where a delete names no version, as `Create` of `s3` does. A delete of a version is harmless when it comes late. **Settled: it is built so** |
| Q5 | **Other bytes under a name that has no record.** A host whose names come from the content cannot take a new name: the file is stuck | an error. The way out needs no new code: `Adopt`, then `Replace`, which finds the copy bad and replaces it. A person decides it, not the host by itself |
| Q6 | **`Reserve` believes a mark that says good.** When the copy went bad since its last reading, good bytes come in and are thrown away | accept it: reading a copy again for each file that comes twice costs more. A host that wants it calls `Replace` when the date is old |
| Q7 | **Adopted files have no piece hashes,** so a part of one cannot be checked | later: `ReadBack` reads the whole file anyway, and could compute them. Version 1 leaves them empty |
