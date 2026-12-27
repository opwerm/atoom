# sealedfile

Files that nobody can read who only holds the store: a backup, a dump, an archive. Each has a key of its own, sealed for recovery keys that work without any service ([record 0081](../docs/decisions/0081-sealed-files.md)).

**Draft: not released, and the form can still change.**

| | |
| --- | --- |
| Go module | `atoom.id/sealedfile` (requires [`key/pair`](../key/pair/README.md) and `filippo.io/age`) |
| Write | `Create`, `Writer.Sum`, `SealedSize`, `NewHeader`, `NewListWriter` |
| Read | `Open` (by offset), `OpenStream`, `ReadHeader` (without a key), `ReadList` |
| Read a range | `OpenKnown` or `File.Parts`, then `Parts.Span` and `Parts.Range` |
| Documentation | [the form, on one page](docs/README.md) |
| Test vectors | [testdata/v1](testdata/v1/vectors.json), for any language |

```go
w, err := sealedfile.Create(ctx, dst, sealedfile.Options{
	ID:       id, // random, made new for each sealing
	Fields:   map[string]string{"name": "dump.sql.zst"},
	Recovery: []sealedfile.Recipient{sealedfile.ToAge(recoveryPublic)},
	Readers:  []sealedfile.Recipient{sealedfile.ToPair(servicePublic)},
})
_, err = io.Copy(w, dump) // of any length
err = w.Close()
sum := w.Sum()            // size and SHA-256 of the content and of the sealed file

s, err := sealedfile.OpenStream(ctx, src, id, []sealedfile.Identity{sealedfile.WithAge(recovery)})
_, err = io.Copy(tmp, s)  // give tmp its name only when this ended without an error
```

- **A writer needs public keys only.** A program that makes a dump at night cannot read the older ones.
- **A file without a recovery key is not written.** A running seal block does not count as one.
- **A restore needs no program of ours:** `age`, `tail`, `head` and `sha256sum` do it ([how](docs/README.md#what-is-encrypted)).
- **A stream is complete only at its end.** `Open` refuses a file that was cut at once; `OpenStream` gives what came before and the error after it.
- **A range of the content is one request to the store.** A host keeps the `Sum` of each file, and the first octets of it if it wants. `OpenKnown` opens the file from them, `Span` says which sealed octets to ask for, and `Range` opens them as they come:

  ```go
  p, err := sealedfile.OpenKnown(ctx, head, sum, id, identities) // head: the first sum.HeaderSize+16 octets of the file
  from, n, err := p.Span(offset, length)
  r, err := p.Range(get(from, n), offset, length)                // get: one request to the store
  ```

  A piece that was changed or moved is an error, never wrong octets. A range says nothing about the rest of the file. The four sizes in the `Sum` must agree with each other; keep them where nobody else can write.
- **A new recovery key needs no new file.** `NewHeader` makes a newer header, which stands beside the file, also in a list for many files. It takes no key away.
- **A card that nobody touched is told apart from a wrong key,** and so is a service that is away: the reading stops with that error.
- **Who wrote a file is not proven.** Compare with a hash that is kept elsewhere.

What stays with the host: the names, the catalogue, the store, the deletion, and which headers belong to which id.

[`atoom-unseal`](../programs/unseal/README.md) opens the files at a rehearsal or a restore with a recovery key alone, and is the plugin with which `age` opens a `pair`.

**Tried on a PC on 2026-12-27:** one file of 6 GB. `atoom-unseal` opened it to a file with 10 MB of memory, and a range of 100 MiB from behind its first 5 GB took 0.2 s from a disk.

**On a small arm64 board with a real card** a small file opens in 147 ms with a half in the card, and in 5 ms without one ([the numbers](../programs/unseal/README.md#on-a-small-board-with-a-real-card)).

**Not tried yet:** a store in the cloud.
