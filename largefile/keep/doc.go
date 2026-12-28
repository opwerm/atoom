// Package keep is what a host that keeps large files needs beside the large file port (record 0093). The Go module is
// atoom.id/largefile/keep. Like atoom.id/blob/copies it opens no address and starts no timer. It has the first part of the
// record's library:
//
//   - [Store] gives blob/copies a store behind the large file port: a file is streamed, so its size is bounded by the driver and
//     not by a message.
//   - [Limit] gives a store a largest speed, shared by copying and reading back.
//
// Pausing a store is the host's loop, and needs nothing from here: the host ends a running pass through its context, and then
// calls no [copies.Copier.CopyStore], [copies.Copier.ReadBack] or [copies.Copier.FindGone] for that store. The store stays a
// target, so the report counts the words it gave.
package keep

import "atoom.id/blob/copies"

var _ copies.Finder = store{}
