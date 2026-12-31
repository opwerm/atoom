`atoom.search.v1alpha1`: a **search** finds documents by their words and their fields. The documents change: they are replaced, relabelled and removed. The search is derived data: whatever it holds can be built again from the host's own store ([record 0067](../../docs/decisions/0067-search-is-a-port-of-its-own-beside-index.md)). To make an append-only log searchable, use the [index port](../../index/docs/index-port.md).

> **The search holds the text in all but form.** It keeps no text, but the word index holds every word, folded, with its place, and ids, tenants, times and fields are in clear. Who can read the database can put a text together again. Protect the database as you protect the texts: an encrypted disk, a file mode or a role for the driver alone. Do not back it up: a backup keeps what was removed. A document that may not be in clear text on that machine is not sent to the search.

The contract is [search.proto](../proto/atoom/search/v1alpha1/search.proto); this page is its rules in prose, and the [conformance kit](../conformance/README.md) holds every driver to them.

Two services, which a host puts on two sockets, so that a driver serves the read side with no way to write:

| Service | Call | Who | What it does |
| --- | --- | --- | --- |
| `SearchWriteService` | `Capabilities` | the host | what the driver serves and what it was built with |
| `SearchWriteService` | `GetCursor` | the feeder | where the feeder stands in one scope |
| `SearchWriteService` | `Apply` | the feeder | changes of one scope and, in the same transaction, the next cursor |
| `SearchWriteService` | `Erase` | the host | frees what removed and replaced documents left in the driver's storage (optional) |
| `SearchReadService` | `Search` | the reader | documents that match, newest first or [best match first](#the-order) |
| `SearchReadService` | `Facets` | the reader | how many match, in all and for each value of a field |
| `SearchReadService` | `Mark` | the reader | where the words of a query are in a text the caller has (`part` names the part it is); reads no data |

## Documents, parts and places

- **A document** has an id, a tenant, a time, declared fields, and parts. Its id is unique in its **scope**, the host's partition key.
- **A part** is one text and where it is: a name and a number, such as `page` 12 or `second` 221. Words reach parts only. A subject or a file name that words must reach is a part.
- **A name part** (the proto calls it an exact part) has a name that the declaration lists (`exact_parts`), such as `from`. It holds a name or an address. Its words are found as they are written only, without case and accents, and never by another form: `carls` does not find Carl there, and `-carl` does not hide Carla. Give each name a part of its own: no phrase runs from one part into the next.
- **A text** is every other part, such as a subject, a page or a message. In a text the forms count.
- **A place** is what a driver keeps as one row. A text is one place, or several when it is longer than the cut: its **pieces**, all with the name and the number of the part. The names of a document are together one place, or several when they do not fit one. A name stays whole in its place. A part without a word is in none.
- **The cut:** a place ends before the word that would be its 4,001st, or the 256th that is written the same, or that would take the place over 500,000 bytes (each word as written, and each different base form once, each with 10 bytes more for what a database keeps with it). The databases cannot hold more in one row and still give the same answers. A page of a book is far below the cut; a table with 300 equal cells is above it.

## Where the words of a query must hold

**A query holds for one text together with all the names of its document.** It also holds for the names alone, so a document with no text is found by its names.

A document may also have no part at all. No word finds it; a query without words finds it by its scope and tenant, its filters and its time.

- **Words of two texts do not meet.** `total invoice` does not find a mail that has `invoice` in its subject and `total` only in its attachment.
- **A long text is one text:** a word on its first page and one on its last are found together.
- **A phrase holds inside one place:** never from a name into a text or into another name, and never across a cut. A phrase that holds joins with words elsewhere, as a word does.
- **`OR` groups and `begin*` join as words do.** `-word` hides a document that has the word anywhere.

A document with From `Anna Vogel`, To `Bert Smit`, a subject `invoice of May` and an attachment text `total amount`:

| Query | Found | Why |
| --- | --- | --- |
| `anna invoice` | yes | a name and a word of one text |
| `anna bert` | yes | names alone |
| `"anna vogel" invoice` | yes | a phrase inside one name, and a word of a text |
| `"vogel invoice"` | no | a phrase from a name into a text |
| `"vogel bert"` | no | a phrase from one name into another |
| `total bert` | yes | the attachment text, with a name |
| `total invoice` | no | two texts |
| `total invoice anna` | no | two texts, whatever the names |
| `invoice -bert` | no | the minus holds for the whole document |
| `annas invoice` | no | a name has no other forms |
| `invoices anna` | yes | a text has them |

**The words beside a place.** To answer this with one question to the word index, each place keeps, apart from its own words, the different words *beside* it: those of the names, and for a piece of a text those of the other pieces. This room has a budget for each place, set by the declaration: `beside_names` (default 2,000 different words) and `beside_text` (default 8,000). The names are taken in the order of the parts and their words, so that a long list of recipients loses its last ones; the pieces in their order. A word that the place has already costs nothing. Beside a place there are also at most 500,000 bytes, and in one document at most 64 MiB (`Capabilities.document_beside_bytes`), each word counted as its bytes and 10 more.

Words beside are many times the text they come from: with the defaults and three languages, a text of 1 MiB in one part takes some 15 MiB of them, with 23 languages some 30, and a sheet of numbers of 5 MiB or a text of 5 MiB takes the whole 64. A book put as a part for each page, and a mail with 50 attachment names, take next to none. A declaration that names `beside_text` 2,000 takes about a quarter.

**A document that lost words this way is partly searchable.** `Apply` names it in `partly_searchable_ids`, and each hit of it has `partly_searchable`. Each of its words is still found, alone and with the words of the same place; what may be missed is a combination of two places, and a `-word` misses nothing. The mark goes away when the document is put again with fewer words.

## The declaration

The host declares its fields and its languages when it starts the driver (`atoom.search.v1alpha1.Declaration`; its JSON form is the file of a thin main's `--declaration`):

```json
{
  "fields": [
    {"name": "kind", "type": "FIELD_TYPE_TEXT", "facet": true},
    {"name": "label", "type": "FIELD_TYPE_TEXT", "many": true, "facet": true},
    {"name": "size", "type": "FIELD_TYPE_INT"},
    {"name": "membership", "type": "FIELD_TYPE_GROUP", "members": [
      {"name": "folder", "type": "FIELD_TYPE_TEXT", "facet": true},
      {"name": "seen", "type": "FIELD_TYPE_INT"}
    ]}
  ],
  "languages": ["en", "ru", "nl"],
  "exact_parts": ["from", "to"],
  "beside_names": 2000,
  "beside_text": 8000
}
```

- **Fields:** at most 32; a name of `[a-z][a-z0-9_]{0,31}`, not `scope`, `id`, `tenant`, `time_ms`, `fields`, `parts` or `text`, none twice. A type: text (at most 1024 bytes, no NUL, compared as it is), int (a signed 64-bit integer; a time is one, in milliseconds), or group. `many`: several values, at most 1,000, each once. `facet`: counted by `Facets`.
- **A group** is a list of elements whose members belong together, such as a folder and the flags a mail has in it: from 1 to 8 members, text or int, one value each. A filter on a group asks for **one element** that satisfies every condition.
- **Languages:** from 1 to 32 tags that the words library knows ([23 today](../words/README.md)). `word_lists` is the SHA-384 of the `manifest.json` of a release of word lists, or empty for the rules alone. The driver is given the directory of that release, and refuses another one or a file that was changed.
- **Name parts** (`exact_parts`): at most 32 names of parts, each once.
- **Budgets** (`beside_names`, `beside_text`): from 1 to 100,000 different words beside a place; 0 is the default, 2,000 and 8,000.
- **A declaration is part of the build.** A driver keeps a digest of the declaration, of the words library and of its own tables with its data (`Capabilities.build`), and refuses data of another build at its start. The way is a new build beside the running one (below), not a migration.
- The checks are `search.ParseDeclaration` and `search.NewSchema`, held to the vectors in `search/testdata/declarations`.

## Writing

- **There is one cursor for each scope**: a revision, 0 before the first `Apply` and plus 1 at each, and a state that is the feeder's own, at most 64 KiB.
- **Every `Apply` names the revision its feeder read** before it read the documents. At another revision it is refused (`aborted`, reason `version`) and writes nothing, so that a slow feeder never puts an old text over a new one. The changes, the state and the revision are one transaction.
- **The answer names** the documents of its puts that are partly searchable, `partly_searchable_ids`, so that the host can report them.
- **The changes are applied in their order**, at most 1,000. A `put` writes the whole document, in place of one with its id: fields, parts, tenant and time. A `set` replaces the fields it names, whole, and leaves the texts, the tenant and the time; an empty value clears a field. A `set` of a document that is not there at that point writes nothing, and `absent_ids` names it, once. A removal of one that is not there is no error.
- **One bad change refuses the whole request.** A field that is not declared, or a value of another type, is refused and not dropped, so that a filter never misses in silence.

## Reading

- **A query names its scopes and its tenants.** Both are mandatory, from 1 to 100: they are the reader's grant, a filter that no query can leave out. `*` as a tenant means every tenant and stands alone. A document of another scope or tenant is never returned, never counted and never told by a page token.
- **Answers are newest first** unless the request asks for the best match ([the order](#the-order)): by time, then by scope, then by id, each from the largest down, and names compared byte by byte.
- **The port returns no text.** A hit is a document's scope, id, tenant and time, its first matching place, how many places match, and whether it is partly searchable. The host reads the document in its own store, where its own rules hold.
- **A matching place** is one that the whole query holds for, with its own words and those beside it, and that has at least one thing of the query in its own words. `first` is the first of them in the order of the parts, and `count` is their number. A hit in the names counts once, however many names have the words: the names are one place (more only when they do not fit one), told as the first name part of the document.

| Query | `first` | `count` |
| --- | --- | --- |
| `invoice`, in two of three pages | the first of the two | 2 |
| `invoice anna`, `anna` in From | that page: it holds `invoice` itself | 2 |
| `anna bert` | From: the names | 1 |
| `invoice OR anna` | From: the names hold `anna` | 3 |
- **Pages:** at most `page_size` hits (0 is 50, and no page is larger than 200). The token of the next page is empty on the last one. A token is good for the same query on the same build only. A list by pages over data that changes can miss or repeat a document whose time changed between two pages.
- **Filters**, at most 16, must all hold. `any_of` (from 1 to 2,000 values, and at most 25,600 in all filters of a query together; a longer list is refused, never cut), `range` (an int; from `at_least` up to and without `below`), and `element` (a group). A field without a value satisfies none of them. `none` turns a filter round: no value satisfies it, so a document without the field passes. "Unread in `inbox`" and "not in `trash`" are both plain filters.
- **Facets** count the documents that match, and for each field asked the documents that have each value, a document once per value. The largest counts come first, then the smaller value; at most `limit` values (0 is 20, and never more than 100).

## The order

`SearchRequest.order` is `ORDER_NEWEST` (the default, also when it is not set) or `ORDER_BEST_MATCH`. The order changes no answer to the question which documents match, and no hit: only which comes first. `Facets` counts the same.

**What the best match is.** The things of a query are its words, phrases and beginnings that are not hidden, each side of an `OR` on its own. A document scores by [BM25](https://doi.org/10.1561/1500000019), with k1 = 1.2 and b = 0.75:

| Part | What it is |
| --- | --- |
| how rare a thing is | ln(1 + (N - n + 0.5) / (n + 0.5)), where N documents are ranked and n of them have it. A rarer word counts more |
| how often a document has it | the number of its places that hold it in their own words. A text is one place, or several when it is cut; so a word said twice in a short text counts once, and a word on three pages three times. More places add less and less |
| how long the document is | the words of its places that hold any thing (one more for each gap between two names), beside the mean of the ranked ones. A longer text counts each thing less |

The score is the sum over the things. **Equal scores are newest first,** as above.

- **The score is not in the answer, and means nothing but an order inside one answer.** It is made from the documents that are ranked, so the same document scores differently in another query, under another filter and after another write. Do not compare two answers, and set no threshold by it.
- **Nothing that the reader may not see is in it.** N, n and the mean are counted over the documents that match under the query's scopes, tenants, filters and time. A word that is common in another tenant's documents weighs nothing less.
- **The bound.** At most `Capabilities.ranked_documents` are ranked (10,000): the newest that match. When more match, the answer has `ranking_cut`, the pages end with the ranked ones, and the older ones are found newest first, or with a narrower query. So a very old document can be missing from the first pages although it matches best.
- **A query without words has no better match** and is answered newest first, with no bound.
- **Pages.** The token of a page in this order says how many hits came before. A write between two pages can change the order, so a later page can miss or repeat a document. A token is for its order.
- **Names and texts are one document.** A word in a subject counts like one on a page. There are no weights for parts.

## The words of a query

| Written | Finds |
| --- | --- |
| `word` | the word in any form of the query's languages |
| `"a phrase"` | these words as written, in this order, with nothing between them |
| `begin*` | a word that begins so, as written |
| `a OR b` | either; it binds closer than the space: `c a OR b` is "c, and a or b" |
| `-word`, `-"a phrase"`, `-begin*` | hides every document that has this in one of its places |

- **All that is asked must hold for one text together with the names** ([above](#where-the-words-of-a-query-must-hold)).
- **`-word` holds for the whole document:** the word in another part hides it too, and so does another form of it.
- **"As written" is without case and accents**, and never another form of the word.
- **The star** ends a word, and takes at least 3 letters or digits before it: a query with `co*` is refused. Inside a word or a phrase it means nothing: `"invoice* paid"` is the phrase `invoice paid`.
- **Words are runs of letters, digits and marks.** Everything else is a separator. `e-mail` asks for `e` and `mail` in one place, and `e-mai*` for `e` and a word that begins with `mai`. Where one thing is asked for, after a minus and on either side of `OR`, such a word is the phrase of its parts: `-e-mail` hides "e mail" and not a document that has `e` here and `mail` there. A star there stays with the last part: `-e-mai*` hides "e mailbox" too.
- **`OR`** in capitals joins the thing after it to the last thing before it that is not hidden. At the end or before a minus it means nothing. At the start it is a word. `e-mail OR post` asks for the phrase "e mail", or for `post`.
- A quote opens a phrase, also inside a word; a phrase without its second quote ends with the text.
- **At most 1,024 bytes and 64 words.** A text that is empty or white space asks for the filters alone; one that has no word to look for (`???`, or only `-word`) is refused.
- No sign of the text is ever a sign for the database: a driver writes its own query from the words.

## Languages

The language work is done before the database, in [a words library](../words/README.md), so that every database gives the same answers. It splits a text into words, folds them, tells the language of each stretch, and gives each word keys by which its other forms meet it. A key carries its language (`nl:kopen`), so a Spanish "que" is not an English word.

- **`Part.language`** is a hint for a text that is too short to tell.
- **`Query.languages`** names the languages the words of a query may be in; empty is every declared one. **Name them when you know them:** a query is too short to tell its language, so a word is looked for in each. With 23 languages declared that is dozens of keys a word: slower, and it meets more words of other languages.
- **The word lists** find `gekocht` for `kopen`, where rules cannot. They are a release of their own, with their own licences, and not in this repository. Without lists the library works by stemming rules alone, and a text without a hint is taken to be in every declared language.

## Vectors

A driver can keep, beside the words, the vectors of documents, as [`embed`](../../embed/README.md) makes them, and find the documents nearest to the vector of a question ([record 0090](../../docs/decisions/0090-vectors-beside-the-word-search-in-postgresql.md)). It is optional (`Capabilities.vectors`): [search/postgres](../postgres/README.md#vectors) serves it in a database with pgvector; search/sqlite does not. The contract is [vector.proto](../proto/atoom/search/v1alpha1/vector.proto): two more services on the same two sockets.

| Service | Call | Who | What it does |
| --- | --- | --- | --- |
| `SearchVectorWriteService` | `Pending` | the embedder | documents of a scope without a vector in a space, each with a stamp |
| `SearchVectorWriteService` | `PutVectors` | the embedder | the vectors of documents in one space |
| `SearchVectorWriteService` | `DropSpace` | the host | removes a space and its vectors |
| `SearchVectorReadService` | `Nearest` | the reader | the documents nearest to a vector |

- **A space and a kind.** Vectors are compared only within one space, the string that `embed` answers with, and one kind, text or picture. A space and kind has one length, that of its first vector. A new model is a new space beside the old one: fill it, ask in it, drop the old one.
- **Writing:** call `Pending` **before** reading the texts, embed, and write each document with its stamp. A document that was removed or put again since is in `moved_ids` and nothing is written for it; if it is there, it is pending again. A write of a document replaces all its vectors of the space; none takes them away. A removal or a put of a document takes its vectors of every space; a `set` of fields keeps them. The feeder's cursor does not move.
- **`Pending` goes through the ids in their order:** pass the last one as `after_id`. A document that has nothing of a kind, such as no picture, stays pending, so a walk ends when a page is empty.
- **Parts:** a document has up to 1,000 vectors in a space, each with the name and position of its part. It counts once in an answer, with its nearest one, which the hit names.
- **The grant and the filters** of `Nearest` are a `Query` without words, held to the same rules as a word search and put to the documents before the limit: a hidden document takes no place, and is not told by anything in the answer. (An approximate index adds what its driver's page says.)
- **The answer** is at most `limit` documents (10, never more than 200), the nearest first, equal ones newest first, with the cosine as `similarity`. There are no pages. The similarity orders one answer: between spaces and kinds it does not compare.
- **Words and meaning together:** ask both and join the two lists by place with `search.Fuse` (reciprocal rank fusion, k = `search.FuseK`). The port joins nothing itself. Measure a way of joining on your own questions before you trust it ([record 0078](../../docs/decisions/0078-embed-and-rerank-are-two-ports.md)).
- **Protect the vectors as the texts:** much of a text can be guessed from its vector. They are not logged, and `Erase` writes their tables again.
- **Limits:** 16 spaces and kinds, a space name of 256 bytes, a vector of 1 to 16,000 finite numbers that are not all zero, 1,000 documents in a `PutVectors` and in the answer of `Pending`, and a message of 64 MiB (some 20,000 vectors of 768 numbers).

| Code | Reason | When |
| --- | --- | --- |
| `invalid_argument` | `argument` | as for the search; `space` is also a 17th space, `documents.vectors.values` and `vector` another length than the space's |
| `unimplemented` | `rule` | a database without the extension |

## Removing for good

**A removal hides a document at once, and frees its words later.** After it no query finds the document, but databases leave deleted bytes in their files. `Erase` takes out what was removed and replaced before it, words, ids and fields, and answers when it is done. It is optional (`Capabilities.erase`; without it the call is `unimplemented`, reason `rule`). It can take long and needs free space for a copy of the data: a host calls it after a purge, not after each change. Each driver's page says what it does.

`Erase` does not reach a database's archive or backup, a write-ahead log beyond what the driver's page says, a replica that is behind, or a disk's spare blocks. A host that promises a purge states those times itself.

## Building again beside the running version

A new declaration, a new words library, new word lists or new tables are a new build:

1. The host starts a second driver with the new declaration, in another place: a file, a PostgreSQL schema.
2. The feeder reads the cursor of both before it reads documents, and applies every change to both.
3. It walks the store page by page and puts every document into the new build, with the position of the walk in the cursor's state, so that a restart goes on from there.
4. At the end of the walk the host points its readers at the new driver and stops the old one. A page token of the old build is refused; the reader asks again from the first page.

## Limits

Those of a request are above. Besides: a scope, a tenant and an id have from 1 to 512 bytes and no control character, and a document's tenant is not `*`; a part's name has at most 128 bytes; a document has at most 65,536 places; a text to mark has at most 1 MiB.

**An `Apply` of several documents writes at most 64 MiB** (`Capabilities.request_bytes`), counted over the documents that it puts or sets fields on, as this is what takes a database time:

- each place: 256;
- each word of a place as written, and each different base form of its words once for the place: its bytes and 10 more. With many languages the base forms are most of it;
- each word beside a place: the same;
- each value of a field, or of a member of an element: its text's bytes and 128 more.

It bounds how long one `Apply` holds the database's writer, which in SQLite everything else waits for. Over it the request is refused (`invalid_argument`, reason `argument`, path `changes`) and nothing of it is written: the feeder sends fewer documents. **An `Apply` of one document is never held to it**, so that every document can be written, and a very large one holds the writer as long as it takes: a text of 60 MiB took SQLite from 35 to 60 s. The words are known only as the places are made, so the refusal comes inside the transaction, which is rolled back. Removals are not counted, nor are the values that a put or a set replaces.

**Remove or replace very large documents in small requests: at most about 50 changes each.** The time of a removal or a replacement grows with what is stored of the document, not with the request, and SQLite has one writer: everything that writes waits. Measured on SQLite, removing or replacing documents of 65,536 places took about 0.55 s each, and 200 texts of 1 MiB or 200 documents of 32,000 field values took from 6 to 22 s. The caller splits a batch into several `Apply`s, each with the revision that the one before it gave; all but the last send the state that the cursor already has, so that a restart does the batch again. The parts are then not atomic together: a reader may see some documents changed and others not yet.

A put that a later put or a removal of the same id supersedes is not written, and is not held to the limit of places. The revision is checked before the places are made: a stale one is `aborted`, also when a document has too many places.

The largest message is the server's: a thin main reads one of up to 64 MiB on the write side.

## Refusals

Every refusal is a Connect error with the `Refusal` detail of [common](../../common/docs/refusal.md): a reason from a closed list and the path of the field at fault, never a value.

| Code | Reason | When |
| --- | --- | --- |
| `invalid_argument` | `argument` | a field that is not acceptable; the path says which (`query.scopes`, `query.tenants`, `query.text`, `query.filters.field`, `changes.put.fields`, `page_token`, ...); `changes` is also an `Apply` of several documents that writes too much (Limits) |
| `aborted` | `version` | `Apply` at a revision that is not the scope's (`expect_revision`) |
| `unimplemented` | `rule` | `Erase` of a driver that does not serve it |
| `unavailable` | `engine` | the database failed; the message is the reason only |

Nothing of a text, a query or a word is logged.

## Drivers

| Driver | Backend | `Erase` | Where it fits |
| --- | --- | --- | --- |
| [search/sqlite](../sqlite/README.md) | one SQLite file with FTS5 | yes | a search that fits on one disk and one writer |
| [search/postgres](../postgres/README.md) | one PostgreSQL schema | yes | a server that several processes reach |
| `search/rqlite` | rqlite, replicated SQLite | not found yet | planned (record 0067) |

The SQL of the drivers is in one place, [`search/engine`](../engine/README.md): a driver gives it a database that runs a list of statements in one transaction.

A very common word is slow in a large search: every match is read before the first page, in both orders. The best match then reads the places of the ranked documents once more, at most 10,000 of them, and sorts them anew for every page. The drivers' pages have measurements.

**What a reader can learn from the time of an answer:** the word index is one for all tenants, so the time of a query grows with the matches of every tenant, also of those the query may not see. Their number is never answered, but a reader who measures many queries can tell a word that is common elsewhere from one that is not. A host for which that matters gives each such tenant a search of its own: a file, a schema.

## A driver of your own

Serve the two services on sockets or mount them in a process, and run the kit against them: `search-conformance --socket PATH --read-socket PATH`, with the driver started under the kit's declaration (`search-conformance --print-declaration`). A driver passes the suite or it is not a driver. The kit compares with its own model over the words library of this repository, so a driver must use the same one.
