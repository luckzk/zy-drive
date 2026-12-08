// SPDX-License-Identifier: MPL-2.0
// Package cache owns SQLite storage: node cache, path-ref mapping,
// delta cursors, transfers, sync jobs, baselines, runs and secrets
// references. It only stores and retrieves — business rules live in
// app/sync/transfer. Tables can be rebuilt (nodes, idmap) without losing
// user data; losing transfers or baselines is not acceptable, so those
// writes are transactional.
package cache

import (
	"database/sql"
	"fmt"
	"sync"

	_ "modernc.org/sqlite"
)

// DB wraps a SQLite connection with the project schema applied.
type DB struct {
	SQL *sql.DB

	// mu serializes the two operations that must never interleave
	// (v0.25.0, B7): the Agent API inserting a job that references
	// a mount (server.storeJob) and a job delete counting that
	// mount's references and then deleting it
	// (agentrun.DeleteJob). Both sides run through RunSerialized
	// on this same *DB, so a job can never be created against a
	// mount deleted a moment earlier, and two deletes can never
	// both count 0 and delete the same mount. It is a plain
	// in-process mutex: the low-level Exec helpers never take it
	// themselves, so callers must not nest RunSerialized calls.
	mu sync.Mutex

	// localCodec seals vault-mount local records (v0.71.0, see
	// local_codec.go). Nil until the app layer attaches it.
	localCodec LocalCodec
}

// RunSerialized runs fn while holding the DB-wide serializing
// mutex (see DB.mu). Use it only for the short check-then-act
// sections listed there; never nest it.
func (db *DB) RunSerialized(fn func() error) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	return fn()
}

// Open opens (creating if needed) the SQLite file at path and applies
// pending migrations. Migrations only move forward.
func Open(path string) (*DB, error) {
	sqlDB, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, fmt.Errorf("cache: open %s: %w", path, err)
	}
	if err := sqlDB.Ping(); err != nil {
		return nil, fmt.Errorf("cache: ping %s: %w", path, err)
	}
	db := &DB{SQL: sqlDB}
	if err := db.Migrate(); err != nil {
		_ = sqlDB.Close()
		return nil, err
	}
	return db, nil
}

// Close closes the database.
func (db *DB) Close() error { return db.SQL.Close() }
