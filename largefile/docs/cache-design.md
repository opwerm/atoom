# The cache

The design of step 5 of [record 0093](../../docs/decisions/0093-large-files-are-a-port-of-their-own.md): a far store is cheap to read. It is a part of `keep`: `keep.Cache`, given to a `keep.Reader`. No call of the contract changes.

- **What it holds:** pieces as they are stored, each a file named by its SHA-256, in the directory `.pieces` below the one the host names. So a sealed file lies there sealed, and no file of a store can be named like one: a path of the port never starts with a dot.
- **Which reads:** the checked read of a file that has piece hashes. It asks the cache for a piece before any store, and gives it the piece that a store gave and that is right. A read as it is, and of a file without piece hashes, goes past the cache.
- **A piece is checked each time it is served.** One that is wrong is removed and asked of the stores. So the cache needs no sync and no repair, and a crash costs nothing: what is half written has a temporary name and is removed at the next start.
- **A largest size** in bytes. The piece used longest ago goes first; after a start the order is that of the files' times. A piece over the largest size is not kept, and one whose file cannot be removed stays counted.
- **A cache never fails a read.** A disk that is full or gone is a miss.
- **One process.** Two on one directory each count for themselves, so it grows past its size; nothing wrong is served.
- **It is not a copy.** No mark counts it, and it can be removed at any time.

## Tests

A second read asks no store; a damaged piece is asked again and repaired; the size holds and the oldest goes first; a new process finds the pieces; what is not the cache's in the directory stays.
