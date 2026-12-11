// SPDX-License-Identifier: MPL-2.0
package cache

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// TestMigrateBackfillsSortOrder builds a v23-style database by hand
// (mounts table without sort_order, schema_migrations 1..23),
// opens it through cache.Open, and checks that v24+v25 number the
// mounts by creation order inside each group — so an upgrade never
// reorders the sidebar.
func TestMigrateBackfillsSortOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v23.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	// Minimal v23 mounts table: every column the backfill and
	// ListMounts touch, minus sort_order.
	if _, err := raw.Exec(`CREATE TABLE mounts (
		id TEXT PRIMARY KEY,
		display_name TEXT NOT NULL,
		provider TEXT NOT NULL,
		account_id TEXT NOT NULL,
		root_ref TEXT NOT NULL DEFAULT '',
		root_label TEXT NOT NULL DEFAULT '',
		caps_json TEXT NOT NULL DEFAULT '{}',
		status TEXT NOT NULL DEFAULT 'ok',
		group_name TEXT NOT NULL DEFAULT '',
		config_json TEXT NOT NULL DEFAULT '{}',
		verified INTEGER NOT NULL DEFAULT 1,
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL
	)`); err != nil {
		t.Fatalf("create mounts: %v", err)
	}
	// Minimal v23 sync_jobs / runs tables: a real v23 database
	// has them (created by the v1 migration); the v28/v29
	// migrations ALTER them, so the fixture needs the tables to
	// exist even though no rows are seeded.
	if _, err := raw.Exec(`CREATE TABLE sync_jobs (
		id TEXT PRIMARY KEY, name TEXT NOT NULL,
		src_mount TEXT NOT NULL, src_ref TEXT NOT NULL DEFAULT '',
		dst_mount TEXT NOT NULL, dst_ref TEXT NOT NULL DEFAULT '',
		direction TEXT NOT NULL, compare TEXT NOT NULL DEFAULT 'size+time',
		exclude_json TEXT NOT NULL DEFAULT '[]', schedule TEXT NOT NULL DEFAULT '',
		run_on TEXT NOT NULL DEFAULT 'local', enabled INTEGER NOT NULL DEFAULT 1,
		last_run_at TEXT, last_run_ok INTEGER NOT NULL DEFAULT 0,
		next_run_at TEXT, created_at TEXT NOT NULL, updated_at TEXT NOT NULL
	)`); err != nil {
		t.Fatalf("create sync_jobs: %v", err)
	}
	if _, err := raw.Exec(`CREATE TABLE runs (
		id TEXT PRIMARY KEY, job_id TEXT NOT NULL, status TEXT NOT NULL,
		plan_json TEXT NOT NULL DEFAULT '{}', started_at TEXT NOT NULL,
		ended_at TEXT, error TEXT NOT NULL DEFAULT ''
	)`); err != nil {
		t.Fatalf("create runs: %v", err)
	}
	// Minimal v23 nodes table: a real v23 database has it
	// (created by the v1 migration); the v30–v32 migrations
	// ALTER it, so the fixture needs the table to exist even
	// though no rows are seeded.
	if _, err := raw.Exec(`CREATE TABLE nodes (
		mount_id TEXT NOT NULL, path TEXT NOT NULL,
		ref TEXT NOT NULL, is_dir INTEGER NOT NULL DEFAULT 0,
		size INTEGER NOT NULL DEFAULT -1,
		mod_time TEXT NOT NULL DEFAULT '',
		hash TEXT NOT NULL DEFAULT '',
		hash_kind TEXT NOT NULL DEFAULT '',
		mime TEXT NOT NULL DEFAULT '',
		PRIMARY KEY (mount_id, path)
	)`); err != nil {
		t.Fatalf("create nodes: %v", err)
	}
	// Minimal v23 transfers table in its v23 shape: a real v23
	// database has it (created by the v1 migration, delete_source
	// added by v23); the v40–v44 migrations ALTER it, so the
	// fixture needs the table to exist even though no rows are
	// seeded.
	if _, err := raw.Exec(`CREATE TABLE transfers (
		id TEXT PRIMARY KEY, kind TEXT NOT NULL,
		job_id TEXT NOT NULL DEFAULT '', run_id TEXT NOT NULL DEFAULT '',
		src_mount TEXT NOT NULL DEFAULT '', src_ref TEXT NOT NULL DEFAULT '',
		dst_mount TEXT NOT NULL DEFAULT '', dst_ref TEXT NOT NULL DEFAULT '',
		size INTEGER NOT NULL DEFAULT 0, done INTEGER NOT NULL DEFAULT 0,
		status TEXT NOT NULL DEFAULT 'queued', speed_bps INTEGER NOT NULL DEFAULT 0,
		retries INTEGER NOT NULL DEFAULT 0, error TEXT NOT NULL DEFAULT '',
		session_id TEXT NOT NULL DEFAULT '', delete_source INTEGER NOT NULL DEFAULT 0,
		created_at TEXT NOT NULL, updated_at TEXT NOT NULL
	)`); err != nil {
		t.Fatalf("create transfers: %v", err)
	}
	// Minimal v23 upload_sessions table in its v21 shape: a
	// real v23 database has it (created by the v21 migration);
	// the v33–v39 migrations ALTER it, so the fixture needs
	// the table to exist even though no rows are seeded.
	if _, err := raw.Exec(`CREATE TABLE upload_sessions (
		mount_id TEXT NOT NULL, ref TEXT NOT NULL,
		size INTEGER NOT NULL,
		session_id TEXT NOT NULL DEFAULT '',
		remote_id TEXT NOT NULL DEFAULT '',
		remote_key TEXT NOT NULL DEFAULT '',
		parts_json TEXT NOT NULL DEFAULT '[]',
		updated_at TEXT NOT NULL,
		PRIMARY KEY (mount_id, ref, size)
	)`); err != nil {
		t.Fatalf("create upload_sessions: %v", err)
	}
	if _, err := raw.Exec(`CREATE TABLE schema_migrations (
		version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)`); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	for v := 1; v <= 23; v++ {
		if _, err := raw.Exec(`INSERT INTO schema_migrations (version, applied_at) VALUES (?, '2026-11-26T00:00:00Z')`, v); err != nil {
			t.Fatalf("seed migration %d: %v", v, err)
		}
	}
	// Deliberately out of creation order in the INSERTs: the
	// backfill must follow created_at, not row order.
	rows := []struct{ id, name, group, created string }{
		{"m2", "工作-2", "工作", "2026-11-26T10:01:00Z"},
		{"p2", "个人-2", "个人", "2026-11-26T10:01:00Z"},
		{"m1", "工作-1", "工作", "2026-11-26T10:00:00Z"},
		{"m3", "工作-3", "工作", "2026-11-26T10:02:00Z"},
		{"p1", "个人-1", "个人", "2026-11-26T10:00:00Z"},
	}
	for _, r := range rows {
		if _, err := raw.Exec(`INSERT INTO mounts
			(id, display_name, provider, account_id, group_name, created_at, updated_at)
			VALUES (?, ?, 'local', ?, ?, ?, ?)`,
			r.id, r.name, "mount:"+r.id, r.group, r.created, r.created); err != nil {
			t.Fatalf("insert %s: %v", r.id, err)
		}
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw db: %v", err)
	}

	db, err := Open(path)
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	defer db.Close()
	if v, err := db.SchemaVersion(); err != nil || v != 68 {
		t.Fatalf("schema version = %d, err = %v, want 68", v, err)
	}
	got, err := db.ListMounts()
	if err != nil {
		t.Fatalf("ListMounts: %v", err)
	}
	want := map[string]int{"工作-1": 0, "工作-2": 1, "工作-3": 2, "个人-1": 0, "个人-2": 1}
	if len(got) != len(want) {
		t.Fatalf("got %d mounts, want %d", len(got), len(want))
	}
	for _, pm := range got {
		if want[pm.Mount.DisplayName] != pm.Mount.SortOrder {
			t.Fatalf("mount %s sort_order = %d, want %d", pm.Mount.DisplayName, pm.Mount.SortOrder, want[pm.Mount.DisplayName])
		}
	}
}
