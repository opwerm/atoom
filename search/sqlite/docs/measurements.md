# Measurements of search/sqlite

Measured on 2026-12-25, one run, on a shared computer with 32 cores that was busy: the load average was 27 to 55, and the disk was in use by others. Read the numbers as an upper bound and not as a promise.

**The data:** 1,000,000 made-up documents of 20 to 100 words, drawn from 200,000 made-up words where few are common and most are rare; 8 scopes, 100 tenants, three fields. Languages en, nl and ru, with word lists. Queries go through the Connect handler in the same process, over all scopes and all tenants if not said otherwise, 200 of each kind (5 of the most common word), a page of 50.

| | |
| --- | --- |
| Loading, 8 feeders, 1,000 documents in an `Apply` | 11 min 28 s, 1,454 documents a second |
| The file after it | 1.16 GB |

| Query | Median | 95 of 100 below | Documents that match (median) |
| --- | --- | --- | --- |
| one word | 5.9 ms | 63 ms | 565 |
| one word, one scope and one tenant | 3.4 ms | 29 ms | 0 |
| two words of one document | 11 ms | 160 ms | 49 |
| a phrase of two words | 2.5 ms | 23 ms | 1 |
| `begin*`, 5 letters | 5.3 ms | 28 ms | 713 |
| `word -word` | 6.2 ms | 28 ms | 596 |
| one of the three most common words | 834 ms | 876 ms | 575,706 |
| no words, one scope and one tenant | 0.8 ms | 1.2 ms | 1,235 |
| no words, one label | 55 ms | 99 ms | 19,935 |

- **Several writers:** 8 writers wrote 400 requests of 20 documents to one scope, each trying again when it was refused. Every request went in once: revision 400, 8,000 documents, and 8,000 by a word they share. It took 62 s with 2,961 tries, and 9 s in an earlier run when the disk was free. A write waits for the disk.
- **A new build beside the running one:** 100,000 documents in 3 min, while a feeder changed documents in both. Afterwards both had the same 270 changed documents, and 200 of 200 queries had the same count. One word took 18 ms at the median meanwhile, and 117 ms at the 95th.
- **`Erase`** after 1,000 removals: 5 min 43 s. Writes wait meanwhile. The write-ahead log grew to 1 GB.

**The largest query** (64 words, 23 languages declared with their lists and none named: 2,547 base forms) over 20,000 documents: 0.2 s when all words must hold, 0.5 s for any of them, which 19,966 documents have. With one language named, 0.07 s. To mark such a query in a text of 1 MiB took 0.9 s.
