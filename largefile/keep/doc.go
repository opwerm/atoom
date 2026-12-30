// Package keep is what a host that keeps large files needs beside the large file port (record 0093). The Go module is
// atoom.id/largefile/keep. Like atoom.id/blob/copies it opens no address and starts no timer of its own: the only timers are
// those of a call. It has these parts of the record's library:
//
//   - [Store] gives blob/copies a store behind the large file port: a file is streamed, so its size is bounded by the driver and
//     not by a message.
//   - [Limit] gives a store a largest speed, shared by copying and reading back.
//   - [Cache] keeps checked pieces on a local disk, for a [Reader].
//   - [Reader] reads a file that several stores hold, or a range of it, and goes on with the next store when one fails.
//   - [Upload] sends one file, and succeeds only when the store holds exactly its bytes. With [Resume] an upload that broke off
//     goes on.
//   - [Keeper] is the work on one store over the host's list of files ([Files]): it copies what is missing, reads back, looks for
//     what is gone, and replaces a bad copy with good bytes.
//
// Pausing a store is the host's loop, and needs nothing from here: the host ends a running pass through its context, and then
// calls no [copies.Copier.CopyStore], [copies.Copier.ReadBack] or [copies.Copier.FindGone] for that store, or none of a
// [Keeper]. The store stays a target, so the report counts the words it gave.
package keep

import "atoom.id/blob/copies"

var _ copies.Finder = store{}
