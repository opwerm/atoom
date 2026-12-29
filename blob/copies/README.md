# blob/copies

A library that copies a log of files that never change between stores, in order, and says how safe each file is ([record 0089](../../docs/decisions/0089-a-log-of-files-that-never-change-is-copied-in-order.md)). It opens no address and starts no timer: the host calls it, and says when. Go: module `atoom.id/blob/copies`.

```go
c, err := copies.New(copies.Options{
    Source: copies.Dir("/var/lib/example/log"),
    State:  state, // copies.NewFileState(path), copies.NewMemoryState(), or your own
    Alert:  func(a copies.Alert) { ... },
    Targets: []copies.Target{
        {Name: "house", Word: copies.Home, Store: copies.Receiver(client)},
        {Name: "vault", Word: copies.Outside, Store: copies.Port(s3Client), ReadBack: 30 * 24 * time.Hour},
    },
})

err = c.Copy(ctx, lines)               // one pass, every store side by side
err = c.ReadBack(ctx, "vault", lines)  // read the copies that are due
err = c.LookAgain(ctx, "vault", line, name)
at, err = c.FindGone(ctx, "vault", at, linesInRange) // one page of the listing: what is gone, with nothing read
err = c.Forget(ctx, line.Name)         // a line the host does not have any more
report, err := c.Report(ctx, lines)    // words, dates, the age of the oldest file not yet outside
```

## What the host gives

| | |
| --- | --- |
| Lines | each with its files in the order in which they were completed, all of them each time: name, size, SHA-256 of the bytes as stored, and the time of completion |
| A source | where a file is read from. `Open` is called for each file and each try, so it may choose another copy |
| Targets | each store with its name, the word it makes (`home` or `outside`), how often a copy is read back (0: never) |
| A state | how far each line is in each store: one mark for each file put there. `NewFileState` keeps it in one JSON file, written whole |

## The rules

- **Order.** A line is copied file by file. A file that cannot be copied holds up its line in that store: not another line, and not another store.
- **Words.** A file has a word only when every earlier file of its line has it. A word that several stores make needs every one of them. The first word of the record, "written", is the host's own: the library is told of a file when it is there.
- **Dates.** `Put` is when the file was put there, or first found there. `Found` is when it was last read back and found right.
- **Checks.** The source is read and checked before anything is sent, and checked again as it is sent. A copy is checked when it is read back.
- **"There already" is not enough.** The copy is read and compared. Other bytes raise `differs` and stop the line. A receiver compares by itself.
- **Only adds.** A damaged copy stays as it is and loses its word (`bad in a copy`). Repair the store yourself, then call `LookAgain`. A copy that is **gone** also loses its word, and the next `Copy` adds it again: that replaces nothing.
- **Lost state.** When the marks of a line are empty, the store is listed, and what is there is compared and not sent. A receiver cannot be listed: the files are sent again, and it says which are there.
- **A state that is never lost.** A new line has no marks either, so with one file in each line every pass with a new file lists the store. `Options.StateKept` says that empty marks mean a new line: its files are sent with no listing. A name that is taken is still read and compared, so a wrong setting costs time, the sending of what is there, and never a wrong word. Set it only when the state is as safe as the host's list of files: in the same database, restored as a whole, for one. Not with `NewMemoryState`.
- **A finished line** costs the reading of its marks: no call to a store, no open file, no goroutine.

## What is gone, without reading

`ReadBack` reads, and so it is slow to notice a copy that is lost. `FindGone` uses the store's listing, one page at a time, in the order of the names.

- The host gives the lines with a file in the range of the page, through a `Lines` function: every file it knows there, also one that is on its way.
- `Lines` may give them all at once, or in batches: it is called again after the greatest name of the range that it gave, until it gives none further. A batch is complete up to its greatest name, so no file below it comes later. With one file a line, that is the next lines in the order of the names. The last page has no upper end: give batches when the host knows many names behind it.
- A file that was put before the listing began, is not in the page, and is not found when asked for by name, loses its word. The next `Copy` adds it.
- A copy of another size is damaged: it loses its word and stays. A size in the listing that differs is asked for again with `Find`, and that answer is judged; a store without `Finder` has no sizes judged. A store of the blob port says no sizes.
- A name the host does not know raises `unknown in a store`, and stays.
- The call returns where it came to. The host keeps that one string; a lost one starts from the beginning, and `""` comes back after the last page.
- **A store that lost much**, or came back empty: a call that has found 100 copies gone stops, raises `much gone from a store` once, and returns the position it was given with `ErrMuchGone`, so that a loop over the pages stops too. Only those 100 lost their words, each asked for by name; the others keep theirs, and no name is called unknown. So one call asks at most 100 times for a copy that is not there. The next call goes on behind them and stops after 100 more. Look at the store when you hear it: until you stop calling, the words are taken back 100 at a time, and `Copy` adds those files again.

## Alerts

`differs`, `bad at the source`, `bad in a copy`, `source missing`, `unknown in a store`, `much gone from a store`. An alert names the store, the line and the file; `unknown in a store` has no line, and `much gone from a store` has neither. It is repeated by each pass that finds the same. An alert is not an error: the calls return the failures of stores, the source and the state. Only `much gone from a store` is both.

## Stores

| Store | What it is |
| --- | --- |
| `Port(client)` | a driver of the [blob port](../docs/blob-port.md). A message holds a whole file: a file is in memory while it is sent or read, and one over the message limit of the other end stays stuck, with an error |
| `Receiver(client)` | a [receiver](../receiver/README.md): takes and compares, and cannot be read |
| `Dir(path)` | a directory, only read: the source, or with `LookOnly` the directory of a receiver |
| [`keep.Store`](../../largefile/keep/README.md) | a driver of the [large file port](../../largefile/docs/largefile-port.md): files of any size, as streams |
| your own | `Store`: `Open`, `Create`, `List`, and `Finder` when it can say a size without reading. `Create` gets the file's name, size and hash, and keeps nothing when its reader returns an error. `List` answers one page in the order of the names |

## Beside a receiver

The sender learns only that a file arrived. On the receiver's machine, run a second `Copier` with `Dir(<root>/<machine>)` as a target with `LookOnly: true`: `Copy` looks for each file, compares it and writes nothing, and `ReadBack` sets the second date. A file that has not arrived is no alert. The same directory can be the source of the copy outside.

## What to know

- A store that comes back empty or older is **not noticed until the copies are read back**. Until then the words stand. Give each store that can be read an interval. A receiver cannot be read by its sender: the library beside it notices, and the host then calls `LookAgain` on the sender, or drops the sender's marks.
- The work on one store is done by one caller at a time: `ReadBack`, `LookAgain`, `FindGone` and `Forget` wait for a running `Copy` of that store. `Report` does not.
- The work on one file ends when **no byte has moved** for `Options.Idle`, five minutes by default. A large file and a slow store take what they take.
- A pass that the host ends (to pause a store, for one) keeps what it did and raises no alert.
- The state file is for one process.
- The library holds no key and opens nothing. Seal the files before they become a log.

Measured on 2026-12-28, on one x86-64 machine with an SSD, 100,000 files of 200 bytes in one line, the state lost: list and compare took 11 s with a directory, and 22 s over the file port with a server in memory on the loopback. A pass over the finished line then took 3 ms and 15 ms. A real store over a network takes a call for each file. To measure again: `ATOOM_COPIES_MEASURE=<empty directory> go test -run TestMeasure -v -timeout 30m .`

Dependencies: the port ([`atoom.id/blob`](../README.md)) and [`common`](../../common/README.md).
