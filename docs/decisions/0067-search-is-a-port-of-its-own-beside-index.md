# 0067. Search is a port of its own beside `index`

Status: accepted, 2026-12-25. That full-text search becomes part of atoom is the owner's decision (2026-12-24), and so are the five choices at the end. It supersedes nothing.

## Context

atoom has one port that finds things by words, [`index`](../../index/docs/index-port.md) ([0025](0025-generic-blob-transport-and-index.md)). It is made for the entries of an append-only log. A consumer now needs search over **documents that change**: messages, mails and files, in several languages, with labels that come and go, and with texts that a person may order to be removed.

A prototype was built to see whether one engine can serve this on every database atoom uses. It is about 1,150 lines of Go: an engine, a words library, and one small adapter for each database.

**What was measured on 2026-12-24, on one computer:**

- SQLite, rqlite with three nodes and PostgreSQL 19 gave the same answers as a plain model in memory, in 300 random queries over about 2,400 documents.
- With 200,000 short documents:

  | | SQLite | rqlite, 3 nodes | PostgreSQL |
  | --- | --- | --- | --- |
  | one change of a label, median | 0.1 ms | 17 ms (slowest 557 ms, cause unknown) | 1.7 ms |
  | a page of 50 for a word in 2,014 documents | 4.5 ms | 4.5 ms | 15 ms |
  | a page of 50 for a word in 60,182 documents | 106 ms | 59 ms | 73 ms |
  | four counts over those 60,182 | 200 ms | 139 ms | 110 ms |

- Of 50 hard pairs of word forms in five languages, stemming rules found 27, and rules with word lists found 48.

**What the same answers need.** PostgreSQL keeps 255 places of one word and places up to 16,383 in one text, so a text is cut at 4,000 words or at 255 repeats of a word, on every database alike. A word is at most 400 bytes. In PostgreSQL the other forms of a word get a place and a label of their own, because a word without a place matches every label.

**What was not tested:** finding the language of a paragraph, base words that carry their language, marks in a text, fields whose values belong together, several writers, and more than 200,000 documents. The prototype ran five languages, each word through all of them.

## Decision

1. **`search` is a port of its own**, `atoom.search.v1alpha1`, in `search/`, beside `index`. The [contract](../../search/proto/atoom/search/v1alpha1/search.proto) and [its page](../../search/docs/search-port.md) are part of this record.
2. **It has two services**, as `index` has, so that a host can serve the read side with no way to write: `SearchWriteService` (`Capabilities`, `GetCursor`, `Apply`, `Erase`) and `SearchReadService` (`Search`, `Facets`, `Mark`).
3. **The engine is Go**, one module that writes the SQL, with one driver module for each of SQLite, rqlite and PostgreSQL. The words library is a module of its own with no database in it. `index/sqlite` stays as it is, in Rust.
4. **The grant is in every query.** A document has a scope (the host's partition key) and a tenant. A query names its scopes and its tenants, or it is refused; `*` alone is every tenant. These are the rules of `index`. `Facets` has them too: a count is an answer.
5. **Answers are newest first** (time, then scope and id), by pages. There is no order by best match: the databases rank differently.
6. **The port returns no text.** A hit is a document's id, its first matching place, and how many places match. The host reads the document in its own store, where its own rules hold.

### Own port or extension of `index`

**For an extension.** The two share much: a declaration by the host, a cursor in the transaction of the rows, mandatory partitions and tenants, newest first, pages by key. `index` has one driver today, and its drivers for rqlite and PostgreSQL are planned (step B15). A second port means six drivers and two kits in place of three and one, two pages to read, and a question for every host: which one? Facets and more field types could be added to `index` with no break. Search has one consumer so far, and one consumer does not show what is general.

**For an own port.** The promises are opposite, and each one is something a consumer of the other relies on:

| | `index` | `search` |
| --- | --- | --- |
| what it holds | entries of a log, which never change | documents that are replaced, changed and removed |
| who can take something away | nobody: the write side only adds | the feeder, on every change |
| identity | the hash of the entry | the host's id |
| the cursor | a checkpoint of a Merkle tree: a size that only grows, and a root | a revision, and a state that is the feeder's own |
| an answer | the entry's bytes, as stored | an id and a place; no text is kept |
| words | runs of letters and digits, no word forms | word forms by language |

To extend `index`, `Apply` would learn to replace and remove. Then an indexer that can only add today could hide an entry of a log. Or the declaration would carry a mode for each kind, "a log" or "documents", with other rules for the identity, the cursor and the answer: two contracts under one name. A change of the word rules would change the answers of today's consumers and force a rebuild on them.

**The own port is stronger.** What the extension gets right is kept: the same grant, the same order, the same value types and the same rules for a declaration, so that who knows one knows the other.

**"One engine for both" is a possible end, not the start.** `index/sqlite` is Rust and has other word rules. If `index/rqlite` and `index/postgres` are built, whoever builds them looks first whether the Go engine can serve them with a plain word rule. Until then the two ports share rules, not code.

### The language of the engine

The language is a choice for each driver ([0002](0002-ports-and-drivers-over-connectrpc.md)). A consumer in the other language uses a socket.

| | Go | Rust |
| --- | --- | --- |
| the engine and the words | exist as a prototype, about 1,150 lines; to be made a library | written again, and held to the prototype's answers |
| SQLite | `modernc.org/sqlite`, new in atoom, no cgo, so an executable stays static | `rusqlite`, already used by `index/sqlite` |
| rqlite | a small HTTP client, new in Go | the client of `store/rqlite` can be taken over |
| PostgreSQL | `pgx`, already used by `store/postgres` | a new dependency |
| stemming | Snowball writes Go | Snowball writes Rust |
| the first consumer | Go: links it, one process | one process more and a socket |
| a Rust host | one process more and a socket | links it |

Go costs a second SQLite in the repository. Rust costs a rewrite, a PostgreSQL client and a sidecar for the first consumer. **Pick: Go.** The PostgreSQL driver takes `pgx` at the version that `store/postgres` pins (below 5.13.0 when this was written; the limit is lifted, [0029](0029-the-postgres-store-driver.md)); the prototype used 5.13.0, and one host may link both drivers.

### Documents, parts and places

- **A document** has an id, a tenant, a time, declared fields, and parts.
- **A part** is one text and where it is: a name and a number, such as `page` 12 or `second` 221. Words reach parts only. A subject or a file name that words must reach is a part.
- **A place is what a driver keeps as one row.** A text is one place, or several pieces when it is longer than the cut; the names of a document are together one place, or several. The cut is part of the contract, because it can be seen: a phrase across it is not found. A page of a book is far below the cut; a table with 300 equal cells is above it.

### The words of a query

`word` in any form, `"a phrase"` as written, `begin*`, `a OR b`, and `-word`. A query holds for **one text together with all the names** of a document, or for the names alone; words of two texts do not meet, and a phrase holds inside one place. A hit says the first place that has a word of the query itself ([the rules](../../search/docs/search-port.md#where-the-words-of-a-query-must-hold); how, [below](#words-beside-a-place)).

**`-word` holds for the whole document.** In the prototype it holds for one place, and not for a part: in a part of 5,000 words that holds both "huis" and "koop", `huis -koop` finds the part. Who writes `-word` wants no document with that word. For one place, the answer also changes with the cut and with how a file was split into pages.

The cost of the whole-document rule, measured on 100,000 documents of three parts each (one run on a busy computer, median of seven, milliseconds for a page of 50, one rqlite node):

| Query | Excluded word is in | | SQLite | rqlite | PostgreSQL |
| --- | --- | --- | --- | --- | --- |
| a common word without a rare one | 1,222 documents | one place | 51 | 29 | 82 |
| | | whole document | 61 | 36 | 95 |
| a rare word without a common one | 31,945 documents | one place | 3 | 4 | 13 |
| | | whole document | 13 | 10 | 56 |
| a common word without a common one | 26,914 documents | one place | 48 | 35 | 82 |
| | | whole document | 70 | 43 | 115 |

The rule is one more read of the word index: the set of documents that hold the excluded word. It costs 6 to 42 ms here and grows with that set. Asking document by document is no way out: it took up to 2.3 s on SQLite.

### Languages

- **The language work is done before the database**, in the words library. A database gets plain words, so that every database gives the same answers.
- **The language is found for each paragraph.** `Part.language` is a hint for a paragraph that is too short to tell. A query names the languages its words may be in, or takes every declared one.
- **A base word carries its language** (`nl:kopen`), so that a Spanish "que" is not an English word. With five lists on at once and no language known, up to 25 of 100 common words were joined to a wrong word.
- **Which languages there are is data, not contract.** The aim is 23, with English, Russian and Dutch first. A language counts as supported when the kit's pairs for it pass.
- **The word lists are not in this repository.** Most are CC BY-SA, which is not on the allow list of licences, and 23 of them are about 50 MB. They are published at [opwerm/wordlists](https://github.com/opwerm/wordlists), release v0.1.0. A driver takes a directory and checks it against the digest in the declaration. Without lists it works by the rules alone.

### Fields

- **A field is declared**, with a name, a type, whether it has several values, and whether it is counted. The types are text and a 64-bit integer, as in `index`. **There is no type for a time:** a time is an integer in milliseconds, as 0025 chose, and all three databases kept both types in the same column type. A decimal number is an integer in the host's unit.
- **Values that belong together are a group.** A mail is in the folder `inbox`, unread there, and in the folder `work`, read there. Two lists, one of folders and one of flags, cannot say which flag is in which folder. A group is a list of elements with declared, flat members, and a filter on it asks for **one element** that satisfies every condition.

  | Need | Declared as |
  | --- | --- |
  | a mail's folder with its flags there | group `membership`: `folder` (text), `seen` (int), `flagged` (int) |
  | participants with a role | group `participant`: `role` (text), `address` (text) |
  | labels | text, several values |
  | a size, a due date | int |

- **A group's members are flat and declared:** at most eight, one value each, no group inside a group. An attribute that is not declared is refused, not dropped, so that a filter never misses in silence.
- **`none` turns a filter round:** no value satisfies it, so a document without the field passes. On a group it means no element satisfies all the conditions. "Unread in `inbox`" and "not in `trash`" are both plain filters.
- **`FieldUpdate` replaces a whole field**, and leaves the texts alone. The feeder sends what is true now; it does not add and remove values.
- A group is one table with real columns in each database. Its speed is not measured.

### How a change in `store` reaches the search

A search is another database than the store, so a change is found a moment later, not in the same step. Nothing may be lost on the way.

`store/dynamodb` has no change log (`tail_log: false`); one is designed ([0036](0036-store-port-parity-with-sluis-v1.md)) and not built. The logs of the other drivers are kept for one hour by default. So the way that works on every store is **a mark in the same transaction**:

1. **The writer** puts the document and a mark in one `Transact`. The mark is an item with an empty value, under a prefix of the host's, with the key `<prefix><document key>/<random>`. It says "look at this document again". It holds no text.
2. **The feeder** repeats four steps:
   1. read the cursor of the scope (`GetCursor`);
   2. list some marks, and read their documents with linearizable reads;
   3. `Apply` them at the revision of step 1: a document that is there is a put, one that is gone is a removal;
   4. delete exactly the marks it listed.

**Why nothing is lost.** The mark is written with the document, or neither is. A mark is deleted only after its document was applied. A change that comes after step 2 has a mark of its own, because each key is random. A crash between steps 3 and 4 repeats a put, which changes nothing.

**Why nothing old comes back.** Two feeders may run during a deploy. One may read a document, stop for a minute, and send its old text after the other sent the new one. The cursor stops it: every `Apply` raises the revision, and one at another revision is refused (`aborted`, `version`), so the slow feeder starts again at step 1. The cursor is read before the documents for this reason. So **every `Apply` names a revision**; there is no write without one, as `index` allows. **There is one cursor for each scope**, not one for each writer: two cursors would not see each other.

**What it costs.** On DynamoDB, one conditional put becomes a transaction. By its price rules, for items up to 1 KB, that is four write units in place of one, and one more to delete the mark. The marks are one more write of the 100 in a transaction. This is arithmetic, not a measurement.

The loop is a helper, `search/feed`: it takes a client of the store, one or more clients of the search, and the host's function from a key to a document. A host whose source is a log of its own needs no marks: it keeps its position in the cursor's state.

### Building again beside the running version

A new declaration, a new version of the words library, new word lists or a new schema is a new **build**. A driver keeps the digest of its build with its data and refuses data of another at its start, as `index/sqlite` does.

1. The host starts a second driver with the new declaration, in another place: a file, a PostgreSQL schema, a table prefix.
2. The feeder gets both as targets, and reads the cursor of each before the documents. A mark is deleted when **both** have taken it.
3. The same loop walks the store by key prefix, page by page, and puts every document into the new build. The page token is in the cursor's state, so a restart goes on from there. The walk and the marks use the one cursor, so an old read of the walk cannot cover a newer change.
4. When the walk is at its end and the marks are done, the host points its readers at the new driver and stops the old one. A page token of the old build is refused; the reader asks again from the first page.

The contract needs no call for this. Which build is in use is the host's decision ([0021](0021-drivers-know-no-deployment-shapes.md)).

### What is in clear text, and what removal means

**The search holds the text in all but form.** No text column is kept, but the word index holds every word, folded, with its place. Who can read the database can put a text together again. Ids, tenants, times and fields are in clear too.

- **The `seal` block cannot help.** A database can match a word only if it can compare it. A keyed hash of each word would end `begin*` and would still show which words repeat and where.
- **So the protection is around the database:** an encrypted disk, a file mode closed to others, a database role for the driver alone. A document that may not be in clear text on that machine is not sent to the search. The driver's page says this in its first lines.
- **The search is not backed up.** It is built again from the store. A backup of it would keep what was removed.
- **Nothing of a text is logged**, neither a query nor a word, and a refusal names a field, never a value.

**A removal hides a document at once, and frees its words later.** After a removal no query finds the document. A test looked for a removed word in the files:

| | After the removal | Gone after |
| --- | --- | --- |
| SQLite | still in the file | `optimize` of the word index, with `secure_delete` on; without it, a `VACUUM` too |
| PostgreSQL | still in the table, in every index and in `pg_statistic` | the table and all its indexes are **written again**; `VACUUM` with `REINDEX` is not enough. `pg_statistic` needs a step of its own |
| rqlite | still in the file | not found out; its Raft log also holds the write until a snapshot |

The PostgreSQL line was measured on 19.0 by another program's test, which read the database files after a checkpoint. `VACUUM` leaves the word in the free part of the table's pages. `REPACK (CONCURRENTLY)`, new in PostgreSQL 19, writes the table, its long values and its indexes again; the owner of the table can run it, and it needs free space for a copy of the largest table. On an older server `VACUUM FULL` writes them again too, but it locks the table; that was not run. Replicas and large tables were not tested.

So a purge needs more than a removal, and `Erase` is a call of the contract: it does what the driver's database needs, and answers when it is done. SQLite sets `secure_delete`. `Erase` also empties the words library's cache of word forms, which must have a limit; the prototype's has none. `Erase` is optional (`Capabilities.erase`): `search/rqlite` says no until its way is found.

`Erase` does not reach a PostgreSQL write-ahead log, its archive, a database backup or a disk's spare blocks. A host that promises a purge states those times itself.

### The conformance kit

The kit is a Go program that speaks the contract, with its own declaration (`search-conformance --print-declaration`). It holds a plain model of the contract in memory, and a driver must answer as the model does.

| Group | Cases |
| --- | --- |
| cursor | revision 0 at first; plus 1 at each `Apply`; the state comes back; another revision is `aborted`/`version` and writes nothing; of two writers at one revision one wins |
| changes | a put replaces fields, parts, tenant and time; a set replaces one field and leaves the texts; a set of an absent document is named; a removal of an absent one is quiet; put, set, remove and put of one id in one request keep their order; one bad change refuses the whole request |
| grant | no scope, no tenant, `*` beside a tenant are refused, for `Search` and `Facets`; another tenant's document is never found, never counted and never told by a page token; a put that moves a document to another tenant moves it at once |
| words | folding (`Straße`, `ΟΔΟΣ`, `Łódź`, `й`); phrase; `begin*`; `OR`; two words of two texts are not found together; a text with nothing but separators; only `-word` is refused |
| words beside | a word of a name with a word of a text; names alone; two words on two pages of a long text; a phrase inside one name or piece with a word elsewhere, and none across; the place and count of a hit; the budgets and their mark |
| `-word` | the word in another part, in another place of the same part, and in another form |
| the cut | at 4,000 words and at 255 repeats: both sides are found, a phrase across is not; a word of 3,000 bytes |
| languages | pairs of forms for each language; a word that is in two languages; the hint on a short text; the languages of a query |
| fields | text, int, several values, an absent field; `any_of`, `range`, `none`; what is not declared or of another type is refused |
| groups | the folder with **its** flag, and not with the flag of another folder; a missing member; `none` on a group; a set of a group |
| facets | the total; each document once per value; ties in the order of the value; members of a group; the limit |
| pages | sizes 1, 2 and the default: every document once; equal times; a bad token |
| marks | offsets in bytes of the text as sent, when folding changes its length; a phrase; another form; a query of `-word` alone |
| the same answers | random documents, changes and queries against the model, with a seed that is printed: long texts, groups and removals are in them |

A driver's own tests hold what a kit cannot see: a restart, a killed database, a build refused at the start, and after `Erase` no trace of a removed word in the files. The words library has vectors in `search/words/testdata`, so that a driver in another language can be held to them. The feeder has a test that stops it between any two steps, over every store driver.

## The owner's choices

Decided on 2026-12-24: **A for all five.**

**1. Where search lives.**

- **A. A port of its own, `search`.** Pros: each contract keeps one promise; no consumer of `index` changes. Cons: more drivers and a second kit.
- **B. An extension of `index`.** Pros: one contract, one kit, fewer drivers. Cons: a log's index learns to forget, or carries two modes.
- **Chosen: A.**

**2. The language of the engine.**

- **A. Go for all three drivers.** Pros: the prototype and the first consumer are Go. Cons: a second SQLite beside the Rust one; a Rust host needs a socket.
- **B. Rust.** Pros: `rusqlite` and an rqlite client are there; a Rust host links it. Cons: a rewrite, a PostgreSQL client, a sidecar for the first consumer.
- **Chosen: A.**

**3. What `-word` means.**

- **A. No document with the word.** Pros: what a person means; the cut does not change it. Cons: one more read of the word index, 6 to 42 ms in the test above.
- **B. No place with the word.** Pros: no cost. Cons: a document with the word is still found.
- **Chosen: A.**

**4. Where the word lists live.**

- **A. In a repository and a release of their own, named by a digest.** Pros: atoom stays MIT with no exception; a list is updated without a release of atoom. Cons: one more thing for a host to install.
- **B. In atoom.** Pros: nothing to install. Cons: a share-alike licence in an MIT repository, and about 50 MB.
- **C. No lists.** Pros: nothing to keep. Cons: 27 of 50 hard pairs in place of 48.
- **Chosen: A.** The lists are published at [opwerm/wordlists](https://github.com/opwerm/wordlists), release v0.1.0.

**5. What a purge promises.**

- **A. `Erase` in the contract**, optional for each driver. Pros: a host can say when a word is gone from the database's files. Cons: on PostgreSQL it writes the tables and their indexes again; on rqlite it is still open.
- **B. Removal only, and a new build when a purge must be complete.** Pros: no new call. Cons: a full build for one document.
- **Chosen: A.**

## As built, 2026-12-25

The contract, the kit, the words library, and the drivers for SQLite and PostgreSQL are built. The feeder's helper and `search/rqlite` are not. The whole kit also passed on one node of rqlite 10.6.6 through an adapter of about 100 lines that is not in the repository, with no change to the engine. Where the work left the draft above:

- **The cut has a third edge, by bytes** (500,000). PostgreSQL refuses a tsvector of 1 MiB, and with 23 languages and no lists 4,000 words can have more than that.
- **The words library reads the query** (`Parse`), and its rules are the contract's: `begin*` with fewer than three letters is refused; a word of several parts, such as `e-mail`, is a phrase after a minus and on either side of `OR`, and keeps a star for its last part; a mark is one word, also in a phrase.
- **A part can be exact** (`Declaration.exact_parts`): the words of names and addresses are found as written only. The first consumer needs it.
- **A query holds for a text together with the names.** The draft asked for all words in one place, so "anna invoice" did not find an invoice that Anna sent, and two words of a long text on two sides of a cut were not found. The first consumer needs both. See below.
- **In PostgreSQL the label is not asked for.** A base form has a mark in its key, so it never equals a written word, and the index alone gives the answer. The place of its own stays, so that no phrase meets it.
- **PostgreSQL keeps no statistics** of columns with a caller's data. `pg_statistic` cannot be cleaned by the owner of a table, so the samples must never be taken. SQLite has the same leak in `sqlite_stat4` after an `ANALYZE`, and `Erase` empties it.
- **Tables and indexes have numbers for names**, so that no declaration can give two of them one name. Both drivers act on their own tables only: a PostgreSQL schema may hold others.
- **`Erase` in SQLite copies the file through a temporary file**, not through memory. It holds the living data and has no name; [docs/erase.md](../../search/sqlite/docs/erase.md) says where it lies. Writes wait for an `Erase` no longer than their deadline.
- **`REPACK (CONCURRENTLY)` leaves removed rows out**, also when an older transaction sees them. `VACUUM FULL` and `REPACK` without it keep such rows in silence, so on PostgreSQL 17 and 18 the driver looks at the age of the table and does it again.
- **Time tells something.** The word index is one for all tenants, so the time of a query grows with the matches of all of them. Counts and pages tell nothing. The port's page says what a host can do.

Measurements are with the drivers: [SQLite](../../search/sqlite/docs/measurements.md), [PostgreSQL](../../search/postgres/docs/measurements.md).

### Words beside a place

- **A place keeps the different words beside it**, apart from its own and marked in their keys: those of the other names, and for a piece of a text those of the other pieces. One question to the word index then gives the candidates: every word of the query holds in own or beside words, and at least one in the own words. A query of one thing asks the own words only, as before. Up to four things are asked case by case, `a (b|b') | b a'` for two (`b'` is the word beside), so that the common case stays a plain intersection: asked as `(a|a') (b|b') (a|b)`, two words took SQLite 4.3 ms at the median and 42 ms at the 95th where they now take 3.0 and 31, against 1.9 and 25 before the words beside (200,000 documents).
- **A phrase in a query of several things** is first asked as its words beside. Then each candidate is held to it by a lookup of that document: the phrase stands in the place itself, or in a name or a piece of the same text.
- **The names of a document are one place**, not one for each name part, with a gap between two names that no phrase passes. A place for each name with the other names beside it would grow with the square of the names: a mail to 1,000 people would have 1,001 places of some 2,000 words each. So a hit of a word that is only in names is told as the first name part, and the names count as one place.
- **The words beside have a budget**, because a database holds only so much in a row: `beside_names` and `beside_text` different words for a place (2,000 and 8,000), 500,000 bytes for a place, 64 MiB for a document. A document that lost words is marked, partly searchable, in the answer to `Apply` and in its hits. Honest long documents come near the last bound: a text of 1 MiB in one part takes 15 to 30 MiB of words beside its places, one of 5 MiB the whole 64.
- **An `Apply` of several documents writes at most 64 MiB**, counted as what takes a database time: the words as written, their base forms, the words beside them, 256 for each place and 128 for each value of a field. So it does not hold SQLite's one writer for minutes; more is refused and the feeder sends fewer documents. One document alone is always taken.

## Consequences

- A new directory `search/` with the contract, its stubs, a page, the engine, the words library, three drivers and a kit, and one more module in `buf.yaml`. Nothing that exists changes.
- The order of work: the contract and the kit with its model; the words library with its vectors; SQLite; PostgreSQL; the feeder; then rqlite.
- **A Lambda function has no driver that keeps a file:** SQLite needs a lasting disk. It can use `search/postgres` where it reaches a PostgreSQL.
- **A very common word is slow in a large search.** Newest first means that every match is read before the first page. The time grows with the matches: 60,000 took 59 to 106 ms. A host with millions of documents should measure first.
- A list by pages over data that changes can miss or repeat a document whose time changed between two pages.
- The contract starts at `v1alpha1`: a second consumer may change it.

## What is not decided here

- Parts of words, such as "vertrag" in "Mietvertrag". An index of three-letter pieces was 4 to 7 times larger than the word index in a test. It can be added as a field of the declaration.
- Row-level security in PostgreSQL as a second wall behind the grant.
- The largest document and the largest `Apply`. 1,000 changes are proposed; the bytes need a test on rqlite, where one `Apply` is one entry of the Raft log.
- How long a removal or a replacement holds the writer. The bound of a request counts what is written, not what is removed, and the port's page asks the feeder to send very large documents in small requests. A rule that could be enforced later: an `Apply` of several documents counts the stored places and values that it removes, with one counting query and no change of the schema, and is refused over a bound.

## Roads not taken

| Road | Why not |
| --- | --- |
| The language work of each database | the rules differ between databases and between versions of one, so the answers would |
| Order by best match | each database ranks in its own way, and PostgreSQL's built-in rank knows nothing of how rare a word is |
| Search as a feature of `store` | a store driver never knows what the bytes mean; DynamoDB has no word search |
| The change log as the source | DynamoDB's is not built, and the others keep it for one hour by default: a feeder that was away longer must build everything again |
| The document's text in the mark | a second copy of the text in the store, and two marks of one document would need an order |
| One mark for each document, overwritten | a mark that is deleted and made again starts at version 1 again, so a slow feeder could delete a newer mark |
| A document's version in place of the cursor | the store starts again at version 1 when an item is removed and made again, so an old version can look new |
| A pair as one text, such as `inbox/unread` | it works for one exact pair, and not for "in `inbox`, any flag", a range or a count |
| Fields as one JSON column | rejected for `index` in 0025, for the same reasons |
| Calls to start, fill and switch a build | which build is in use is the host's shape, not the driver's |
