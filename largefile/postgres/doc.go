// Package postgres keeps the state of large files in the host's PostgreSQL database (record 0093): which files there are, and what is
// known of each in each store. The Go module is atoom.id/largefile/postgres. It is a library with no program of its own.
//
// [DB] is a [keep.Files], and it has the calls that take the host's own transaction, so that a file and the message it belongs to are
// recorded together: [DB.Reserve] before the upload, [DB.Record] after it, [DB.Adopt] for files that are in a store already.
// [Migrate] makes the tables in a schema that the host names, [Check] says whether they fit this build, and [Script] gives the same
// SQL for the host's own tool.
//
// Every statement names the schema itself, so the host's search_path does not matter, and the library changes no setting of the host's
// transaction but one: synchronous_commit is raised to on for that transaction when it is off or local.
//
// The design, with the reasons, is largefile/docs/postgres-design.md.
package postgres
