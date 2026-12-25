// Package engine is what the SQL drivers of the search port share: the two services of atoom.search.v1alpha1 over a database that runs a
// list of statements in one transaction. A driver gives it the database and one of the two dialects, SQLite (FTS5) or Postgres (tsvector),
// and does nothing with words, tenants or pages itself, so that every driver answers the same.
//
// No statement needs the answer of one before it, so a write is one request also for a database that is reached over HTTP.
package engine
