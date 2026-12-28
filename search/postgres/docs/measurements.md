# Measurements of search/postgres

Measured on 2026-12-25 with PostgreSQL 19.0 on the same computer (`shared_buffers` 1 GB, `max_wal_size` 512 MB, the rest as it comes), which has 32 cores and was busy: the load average was 13 to 31, and the disk was in use by others. Read the numbers as an upper bound and not as a promise.

**The data:** 1,000,000 made-up documents of 20 to 100 words, drawn from 200,000 made-up words where few are common and most are rare; 8 scopes, 100 tenants, three fields. Languages en, nl and ru, with word lists. Queries go through the Connect handler in the same process, over all scopes and all tenants if not said otherwise, 200 of each kind (5 of the most common word), a page of 50.

| | |
| --- | --- |
| Loading, 8 feeders, 1,000 documents in an `Apply` | 9 min 7 s, 1,829 documents a second (7 min 21 s in another run) |
| The schema after it | 3.5 GB, of which the word index 1.0 GB (6.2 GB and 3.4 GB in the other run) |
| `reindex index concurrently part_words` | 1 min 12 s; the index is 0.5 GB afterwards and the schema 3.0 GB |

| Query | Median | 95 of 100 below | The same just after the load | Documents that match (median) |
| --- | --- | --- | --- | --- |
| one word | 6.9 ms | 89 ms | 20 ms, 365 ms | 565 |
| one word, one scope and one tenant | 4.9 ms | 47 ms | 6.9 ms, 103 ms | 0 |
| two words of one document | 5.6 ms | 260 ms | 6.3 ms, 288 ms | 49 |
| a phrase of two words | 3.1 ms | 230 ms | 3.6 ms, 316 ms | 1 |
| `begin*`, 5 letters | 8.5 ms | 55 ms | 9.8 ms, 58 ms | 713 |
| `word -word` | 8.7 ms | 49 ms | 9.3 ms, 54 ms | 596 |
| one of the three most common words | 2.9 s | 3.1 s | 3.3 s, 3.6 s | 575,706 |
| no words, one scope and one tenant | 0.4 ms | 0.6 ms | 0.5 ms, 0.8 ms | 1,235 |
| no words, one label | 8.9 ms | 14 ms | 13 ms, 17 ms | 19,935 |

- **After a large load the first queries are slow and the index is large.** GIN puts new words in a pending list that each query reads whole, and many feeders at once fill it faster than it is emptied; one first query took 42 s in the other run. Autovacuum empties the list. `vacuum part` does it at once, and `reindex index concurrently part_words` gives the space back. Without the list (`fastupdate = off`) 200,000 documents took 4 min 11 s and not 2 min, and the queries were as fast as with an empty list, so the driver keeps it.
- **Several writers:** 8 writers wrote 400 requests of 20 documents to one scope, each trying again when it was refused. Every request went in once: revision 400, 8,000 documents, and 8,000 by a word they share. It took 17 s with 2,724 tries.
- **A new build beside the running one:** 100,000 documents in 1 min 25 s, while a feeder changed documents in both. Afterwards both had the same 1,363 changed documents, and 200 of 200 queries had the same count. One word took 7.6 ms at the median meanwhile, and 127 ms at the 95th.
- **`Erase`** after 1,000 removals: 2 min 8 s. Writes wait meanwhile.

**The largest query** (64 words, 23 languages declared with their lists and none named: 2,547 base forms) over 20,000 documents: 0.2 s when all words must hold, 0.3 s for any of them. With one language named, 0.2 s.

## With and without the words beside a place

The figures above were taken before a query held for a text together with the names. This compares the build before that with the build after it, on 2026-12-25, with PostgreSQL 19.0 on the same computer under a load of 15 to 80.

**The data:** 200,000 made-up mails: a sender and one to three recipients, each a name part, and a text of 20 to 100 words. Languages en, nl and ru, without word lists. 200 queries of each kind (5 to 7 of the most common words), each asked five times and the shortest time taken; the builds in turns. The schema was 883 MB before and 864 MB after, its word index 199 and 202 MB, after `vacuum` and `reindex`.

| Query, median and 95 of 100 below, ms | before | after |
| --- | --- | --- |
| one word | 1.5, 11 | 1.4, 12 |
| two words | 1.7, 47 | 2.0, 55 |
| a phrase | 1.2, 52 | 1.1, 47 |
| a phrase and a word | 1.0, 8.3 | 1.8, 17 |
| a name and a word (found nothing before) | 0.8, 2.9 | 1.3, 14 |
| the two most common words | 255, 275 | 280, 314 |
| a common phrase and a common word | 262, 268 | 348, 353 |

**A phrase and a word since.** The table's build asked for the phrase among the places of each candidate document, once for each candidate, which took a time that grew with the square of the places of a document. It now takes the candidates once and lists the phrase among the places of their documents only. Over 100,000 documents, both builds in turns, the shortest of ten askings, load 12 to 30: median 1.1 to 1.2 ms before and 1.3 to 1.4 ms after, 95 of 100 below 9 to 10 ms before and 10 to 12 ms after. Two words did not change.

A large document takes more room than before: 290 KB and not 250 KB for a mail to 1,000 people, 444 KB and not 351 KB for a text of 30 pages (12,000 words).

## The best match

Measured on 2026-12-28 with PostgreSQL 18 in a container on a shared computer of 32 cores under a load of 5 to 15. One run: read the times as an upper bound.

**The data:** the public [Belebele](https://github.com/facebookresearch/belebele) passages in English, Dutch and Russian with their questions (903), and the same with 10,299 more passages of Wikipedia that answer none of them. A query is the words of a question without the common ones, joined by `OR`; languages en, nl and ru with word lists; each language a scope of its own. "Three" asks all three scopes at once and names no language. The place is that of the passage the question was written for, in a page of ten. The Wikipedia set was asked every ninth question here.

| Texts, scopes | Order | Right text first | In the first ten | Median | 95 of 100 below |
| --- | --- | --- | --- | --- | --- |
| 1,464, one | newest | 3.9 % | 32.1 % | 24 ms | 27 ms |
| 1,464, one | best match | 89.9 % | 97.6 % | 32 ms | 57 ms |
| 1,464, three | best match | 86.5 % | 97.3 % | 34 ms | 62 ms |
| 11,763, one | newest | 0 % | 7.9 % | 198 ms | 217 ms |
| 11,763, one | best match | 86.1 % | 94.1 % | 265 ms | 462 ms |
| 11,763, three | best match | 85.1 % | 94.1 % | 295 ms | 507 ms |

**Most of the time is the match itself,** which both orders pay: for a question of many words and their forms PostgreSQL, which has no statistics of the contents, reads all places rather than the word index.

## Vectors

The same computer and day, PostgreSQL 18 with pgvector 1.0.0, `shared_buffers` 1 GB. 20,000 documents with one made-up vector of 768 numbers each, 100 questions, the ten nearest. "Clustered" vectors lie around 200 centres; "uniform" ones have no structure, which is the worst case of an approximate index and unlike the vectors of a model. The filters admit 2,000 and 200 documents.

| Vectors | Filter | Exact, median and 95 of 100 below | HNSW, median and 95 of 100 below | Of the true ten, HNSW found |
| --- | --- | --- | --- | --- |
| clustered | none | 106, 122 ms | 22, 25 ms | 100 % |
| clustered | 10 % | 16, 19 ms | 36, 45 ms | 98 % |
| clustered | 1 % | 6, 8 ms | 62, 87 ms | 83 % |
| uniform | none | 109, 125 ms | 23, 31 ms | 33 % |
| uniform | 10 % | 17, 19 ms | 48, 60 ms | 28 % |
| uniform | 1 % | 6, 7 ms | 67, 80 ms | 52 % |

The HNSW columns were measured with the index asked for every query, to show what it costs. The driver asks it only when more than 5,000 documents are admitted, so the two filtered cases here are answered exactly.

Writing the 20,000 vectors, 1,000 to a call, took 11 to 57 s. The table took 160 MB and the index of one space 78 MB; making it took 10 s (clustered) and 24 s (uniform).
