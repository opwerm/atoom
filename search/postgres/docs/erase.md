# Erase in PostgreSQL

PostgreSQL leaves a removed row in its page. `VACUUM` frees the space and not the bytes, also not in an index, and `REINDEX` makes the indexes new and not the table: after both, words, ids and values are still in the files. `Erase` writes every table of the search again, with its indexes and its long values, those of the [vectors](../README.md#vectors) included. The tables of others in the schema are left alone, here and in the statistics below: the driver knows its own from its declaration.

- **From PostgreSQL 19: `REPACK (CONCURRENTLY)`.** Queries and writes go on, but for a moment at the end of each table. It copies the rows that are there and no removed one. It needs a free replication slot (`max_repack_replication_slots`) and `wal_level` of `replica` or more; where it cannot run, the driver goes the way of the older versions.
- **Before: `VACUUM (FULL)`.** Queries and writes of a table wait while it is written. It keeps a removed row that an older transaction can still see, and does not say so. The driver compares the age of the table with its own start and does it again until no such row can be left. The smallest table goes first, so that waiting costs nothing.

Neither can end while a transaction holds a lock on the table. The driver waits for a lock for 10 seconds, so that queries behind it do not wait longer, and tries again after a second, 60 times at most or until the caller's deadline. Then the call is `unavailable`, reason `engine`, and can be repeated.

**The statistics.** `ANALYZE`, which the server runs by itself, writes samples of the values into `pg_statistic`: ids, labels, common words. No rewrite of the tables reaches them, and a role that does not own the database cannot clean that catalogue. So they never get there: the driver sets `statistics 0` on every column with data of a document when it makes the tables. An administrator who raises that number puts the values into the catalogue, and `Erase` does not take them out.

The test `TestEraseLeavesNothing` removes and replaces 100 of 1,000 documents and reads every file of the database, the catalogues included. It finds the words after `VACUUM`, none after `Erase`, and it fails with the statistics on.

- **It needs** free space for a copy of the largest table with its indexes, and the write-ahead log for all of them.
- **It does not reach the write-ahead log.** The log holds the words until PostgreSQL uses its files again or removes them, and an archive or a replication slot keeps them longer. It does not reach a backup, a standby that is behind, or a disk's spare blocks either. A host that promises a purge states those times itself.
- **On PostgreSQL 19, transactions of others:** `REPACK (CONCURRENTLY)` shows an empty table to a transaction of `repeatable read` that began before it and reads the table for the first time after it. The driver's own queries are single statements, so this does not reach them.
