package postgres

import "time"

// CheckServer is the judgement of the server's settings, which no test can set on a shared server.
var CheckServer = checkServer

// FillIn makes AddStore fill in batches of n and call filled after each that did not end it.
func (d *DB) FillIn(n int, filled func()) { d.batch, d.filled = n, filled }

// SetLate sets a Late that [New] refuses, so that a test does not wait ten minutes.
func (d *DB) SetLate(late time.Duration) { d.late = late }

// SetNow sets the clock of the host.
func (d *DB) SetNow(now func() time.Time) { d.now = now }

// Reading gives the statements that a round with nothing to do, and the calls beside it, read with, by name.
func (d *DB) Reading() map[string]string {
	s := d.sql
	return map[string]string{
		"unfinished": s.unfinished, "due": s.due, "between": s.between, "betweenTo": s.betweenTo, "reserved": s.listReserved,
		"file": s.file, "mark": s.mark, "known": s.known, "oldestMissing": s.oldestMissing,
	}
}
