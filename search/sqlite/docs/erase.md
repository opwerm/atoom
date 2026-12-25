# Erase in SQLite

After a removal the words of a document can still be in the file: FTS5 marks the row as removed, and keeps its words until it merges the pieces of its index. `Erase` does this, one write at a time, while queries go on:

1. **It merges the word index into one piece** (`optimize`), which leaves the removed words out.
2. **It empties the tables of `ANALYZE`** when they are there. The driver never runs `ANALYZE`, but an administrator may: `sqlite_stat4` then holds whole ids and values, also of documents that were removed since. The planner goes back to its defaults at the next start.
3. **It writes the file again** (`VACUUM`). The connection also has `secure_delete` on, which writes zeros over what it deletes. Each of the two is enough in the test; without both, ids and values stay.
4. **It copies the write-ahead log into the file and cuts it to nothing.** It waits for queries that still read the log.

The test `TestEraseLeavesNothing` removes and replaces 100 of 1,000 documents and reads the bytes of every file. It fails without step 1, without step 2 after an `ANALYZE`, and without both parts of step 3.

- **It needs** free space for two copies of the living data (the temporary file and the log), and as much time as writing them. Writes wait.
- **It does not reach** the blocks that the file system freed, the spare blocks of a disk, a copy or a snapshot of the file, or the memory of the process. The words library forgets what it remembered.
