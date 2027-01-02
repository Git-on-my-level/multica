package db

import "github.com/jackc/pgx/v5"

// InTx reports whether q runs on an open transaction rather than the pool.
//
// Fork overlay: the fork enqueues some tasks through a TaskService whose
// Queries are the caller's open transaction (NewTaskService(txQueries, nil,
// ...), see child attention and autopilot schedule recovery). Work that would
// otherwise read the pool, such as the connected-apps overlay, must use that
// transaction instead of taking a second connection while it is held.
//
// A nil q is the pool: services built without a database (unit tests) read
// nothing, so callers must be able to ask before dereferencing.
func (q *Queries) InTx() bool {
	if q == nil {
		return false
	}
	_, ok := q.db.(pgx.Tx)
	return ok
}
