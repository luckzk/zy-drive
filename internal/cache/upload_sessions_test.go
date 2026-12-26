// SPDX-License-Identifier: MPL-2.0
package cache

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/luckzk/zy-drive/internal/storage/upload"
)

// TestUploadSessionsMigrationKeepsOldDrimeRows builds a v32-style
// database by hand (upload_sessions in its v21 shape, no v33–v39
// columns, schema_migrations 1..32), seeds one old Drime row, and
// opens it through cache.Open: the v33–v39 migrations must add
// the new columns with defaults, the old row must still load
// with the legacy defaults, and a re-save must persist the new
// fields and read them back.
func TestUploadSessionsMigrationKeepsOldDrimeRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v32.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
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
	// Minimal v32 transfers table in its v23 shape: a real v32
	// database has it (created by the v1 migration,
	// delete_source added by v23); the v40–v44 migrations
	// ALTER it, so the fixture needs the table to exist even
	// though no rows are seeded.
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
	// Minimal v1 nodes table in its v30 shape (storage_class /
	// created_at / shared added by v30–v32): a real v32 database
	// has it, and the v47–v48 / v53 migrations ALTER it, so the
	// fixture needs the table to exist even though no rows are
	// seeded — same pattern as transfers above.
	if _, err := raw.Exec(`CREATE TABLE nodes (
		mount_id TEXT NOT NULL,
		path TEXT NOT NULL,
		ref TEXT NOT NULL,
		is_dir INTEGER NOT NULL DEFAULT 0,
		size INTEGER NOT NULL DEFAULT -1,
		mod_time TEXT NOT NULL DEFAULT '',
		hash TEXT NOT NULL DEFAULT '',
		hash_kind TEXT NOT NULL DEFAULT '',
		mime TEXT NOT NULL DEFAULT '',
		storage_class TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL DEFAULT '',
		shared INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (mount_id, path)
	)`); err != nil {
		t.Fatalf("create nodes: %v", err)
	}
	// Minimal sync_jobs table: the v73 migration ALTERs it
	// (continuous column, v0.72.57), same pattern as above.
	if _, err := raw.Exec(`CREATE TABLE sync_jobs (id TEXT PRIMARY KEY)`); err != nil {
		t.Fatalf("create sync_jobs: %v", err)
	}
	if _, err := raw.Exec(`CREATE TABLE schema_migrations (
		version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)`); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	for v := 1; v <= 32; v++ {
		if _, err := raw.Exec(`INSERT INTO schema_migrations (version, applied_at) VALUES (?, '2026-11-28T00:00:00Z')`, v); err != nil {
			t.Fatalf("seed migration %d: %v", v, err)
		}
	}
	// An old Drime row: parts_json with MD5s, no hashAlgo, and
	// no new columns at all.
	parts := `{"sessionId":"drime-0123456789abcdef","remoteId":"up-1","remoteKey":"uploads/x/x","parts":[` +
		`{"number":1,"size":5000000,"etag":"\"etag-1\"","done":true,"md5":"0123456789abcdef0123456789abcdef"},` +
		`{"number":2,"size":5000000,"done":false},` +
		`{"number":3,"size":2000000,"done":false}]}`
	if _, err := raw.Exec(`INSERT INTO upload_sessions
		(mount_id, ref, size, session_id, remote_id, remote_key, parts_json, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		"mnt-drime", "big.bin", 12_000_000,
		"drime-0123456789abcdef", "up-1", "uploads/x/x", parts,
		"2026-11-28T00:00:00Z"); err != nil {
		t.Fatalf("seed old row: %v", err)
	}
	// The new columns must default, not error, on the old row.
	var provider, blob, fingerprint, status string
	var chunkSize int64
	var expiresAt sql.NullString
	if err := raw.QueryRow(`SELECT provider, session_blob, chunk_size, fingerprint, expires_at, status
		FROM upload_sessions WHERE mount_id = 'mnt-drime'`).Scan(
		&provider, &blob, &chunkSize, &fingerprint, &expiresAt, &status); err == nil {
		t.Fatalf("new columns readable before migration: %v (want an error — the fixture is v32)", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw db: %v", err)
	}

	db, err := Open(path)
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	defer db.Close()
	if v, err := db.SchemaVersion(); err != nil || v != 83 {
		t.Fatalf("schema version = %d, err = %v, want 83", v, err)
	}
	// Defaults on the upgraded old row.
	if err := db.SQL.QueryRow(`SELECT provider, session_blob, chunk_size, fingerprint, expires_at, status
		FROM upload_sessions WHERE mount_id = 'mnt-drime'`).Scan(
		&provider, &blob, &chunkSize, &fingerprint, &expiresAt, &status); err != nil {
		t.Fatalf("select upgraded row: %v", err)
	}
	if provider != "" || blob != "{}" || chunkSize != 0 || fingerprint != "" || expiresAt.Valid || status != "active" {
		t.Fatalf("upgraded defaults: provider=%q blob=%q chunkSize=%d fingerprint=%q expiresAt=%v status=%q, want ('', '{}', 0, '', NULL, 'active')",
			provider, blob, chunkSize, fingerprint, expiresAt, status)
	}
	// The old row still loads: legacy part size derived from
	// parts_json, MD5s intact, new fields at their defaults.
	got, err := db.LoadSession("mnt-drime", "big.bin", 12_000_000)
	if err != nil {
		t.Fatalf("LoadSession: %v", err)
	}
	if got == nil {
		t.Fatal("LoadSession: nil, want the old Drime session")
	}
	if got.ID != "drime-0123456789abcdef" || got.RemoteID != "up-1" || got.RemoteKey != "uploads/x/x" {
		t.Fatalf("LoadSession: id/remote = (%q, %q, %q)", got.ID, got.RemoteID, got.RemoteKey)
	}
	if got.PartSize != 5_000_000 {
		t.Fatalf("LoadSession: PartSize = %d, want 5000000 (derived from parts_json)", got.PartSize)
	}
	if got.DoneBytes() != 5_000_000 {
		t.Fatalf("DoneBytes: got %d, want 5000000", got.DoneBytes())
	}
	if got.Parts[0].MD5 != "0123456789abcdef0123456789abcdef" || got.Parts[0].HashAlgo != "" {
		t.Fatalf("Parts[0]: MD5=%q HashAlgo=%q, want MD5 kept and HashAlgo empty (= md5)", got.Parts[0].MD5, got.Parts[0].HashAlgo)
	}
	if got.Provider != "" || got.Fingerprint != "" || got.ExpiresAt != nil || got.Meta != nil || got.Status != upload.SessionActive || !got.IsResumable() {
		t.Fatalf("legacy defaults: Provider=%q Fingerprint=%q ExpiresAt=%v Meta=%v Status=%q IsResumable=%v",
			got.Provider, got.Fingerprint, got.ExpiresAt, got.Meta, got.Status, got.IsResumable())
	}
}

// TestSessionNewFieldsRoundTrip pins the v0.23.0 Session fields
// through the SQLite store: provider, session_blob (Meta),
// chunk_size (PartSize), fingerprint, expires_at and status all
// survive a save and load, including the empty-status → active
// normalization and the chunk_size-wins part-size rule.
func TestSessionNewFieldsRoundTrip(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	defer db.Close()

	expires := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	modTime := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	fp := upload.ComputeFingerprint(12_000_000, modTime, []byte("first-megabyte-bytes"))
	s, err := upload.NewSession("s-new", "a/b.bin", 12_000_000, 5_000_000)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	s.RemoteID = "up-9"
	s.RemoteKey = "uploads/y/y"
	s.Provider = "s3"
	s.ExpiresAt = &expires
	s.Fingerprint = fp
	s.Status = upload.SessionActive
	s.SetMeta("expirationDateTime", "2026-12-01T00:00:00Z")
	s.SetMeta("etagList", map[string]any{"1": "etag-1"})
	s.SetPartHash(1, upload.HashSHA1, "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef")
	s.MarkUploaded(1, `"etag-1"`, "0123456789abcdef0123456789abcdef")
	// MarkUploaded must not clobber an explicit non-MD5 algo.
	if s.Parts[0].HashAlgo != upload.HashSHA1 {
		t.Fatalf("MarkUploaded clobbered HashAlgo: got %q, want sha1", s.Parts[0].HashAlgo)
	}
	if err := db.SaveSession("mnt-1", s); err != nil {
		t.Fatalf("SaveSession: %v", err)
	}
	// chunk_size persisted the PartSize, not a derived value.
	var chunkSize int64
	if err := db.SQL.QueryRow(`SELECT chunk_size FROM upload_sessions
		WHERE mount_id = 'mnt-1'`).Scan(&chunkSize); err != nil {
		t.Fatalf("select chunk_size: %v", err)
	}
	if chunkSize != 5_000_000 {
		t.Fatalf("chunk_size = %d, want 5000000", chunkSize)
	}
	got, err := db.LoadSession("mnt-1", "a/b.bin", 12_000_000)
	if err != nil {
		t.Fatalf("LoadSession: %v", err)
	}
	if got == nil {
		t.Fatal("LoadSession: nil, want the saved session")
	}
	if got.Provider != "s3" || got.Fingerprint != fp || got.Status != upload.SessionActive || !got.IsResumable() {
		t.Fatalf("new fields: Provider=%q Fingerprint=%q Status=%q IsResumable=%v",
			got.Provider, got.Fingerprint, got.Status, got.IsResumable())
	}
	if got.ExpiresAt == nil || !got.ExpiresAt.Equal(expires) {
		t.Fatalf("ExpiresAt = %v, want %v", got.ExpiresAt, expires)
	}
	if v, ok := got.MetaValue("expirationDateTime"); !ok || v != "2026-12-01T00:00:00Z" {
		t.Fatalf("Meta expirationDateTime = %v, %v", v, ok)
	}
	if v, ok := got.MetaValue("etagList"); !ok {
		t.Fatal("Meta etagList missing")
	} else if m, ok := v.(map[string]any); !ok || m["1"] != "etag-1" {
		t.Fatalf("Meta etagList = %#v, want {1: etag-1}", v)
	}
	if got.PartSize != 5_000_000 || got.Parts[0].HashAlgo != upload.HashSHA1 ||
		got.Parts[0].MD5 != "0123456789abcdef0123456789abcdef" {
		t.Fatalf("part round-trip: PartSize=%d HashAlgo=%q MD5=%q",
			got.PartSize, got.Parts[0].HashAlgo, got.Parts[0].MD5)
	}

	// Empty Status saves as 'active' and loads resumable.
	s2, err := upload.NewSession("s-empty-status", "c/d.bin", 5_000_000, 5_000_000)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if err := db.SaveSession("mnt-1", s2); err != nil {
		t.Fatalf("SaveSession: %v", err)
	}
	got2, err := db.LoadSession("mnt-1", "c/d.bin", 5_000_000)
	if err != nil {
		t.Fatalf("LoadSession: %v", err)
	}
	if got2.Status != upload.SessionActive || !got2.IsResumable() {
		t.Fatalf("empty status: Status=%q IsResumable=%v, want active/true", got2.Status, got2.IsResumable())
	}
	if got2.ExpiresAt != nil || got2.Meta != nil {
		t.Fatalf("empty optionals: ExpiresAt=%v Meta=%v, want nil/nil", got2.ExpiresAt, got2.Meta)
	}

	// A non-active status persists and does not resume.
	s3, err := upload.NewSession("s-expired", "e/f.bin", 5_000_000, 5_000_000)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	s3.Status = upload.SessionExpired
	if err := db.SaveSession("mnt-1", s3); err != nil {
		t.Fatalf("SaveSession: %v", err)
	}
	got3, err := db.LoadSession("mnt-1", "e/f.bin", 5_000_000)
	if err != nil {
		t.Fatalf("LoadSession: %v", err)
	}
	if got3.Status != upload.SessionExpired || got3.IsResumable() {
		t.Fatalf("expired status: Status=%q IsResumable=%v, want expired/false", got3.Status, got3.IsResumable())
	}
}

// TestLoadSessionRejectsCorruptParts (R7): a row whose parts_json
// does not describe the file — a truncated part list, a part
// with the wrong size — loads as "no session", so the driver
// rebuilds from scratch instead of completing a truncated object
// from a corrupt part list.
func TestLoadSessionRejectsCorruptParts(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	defer db.Close()

	s, err := upload.NewSession("s-corrupt", "a/b.bin", 12_000_000, 5_000_000)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	s.RemoteID = "up-1"
	s.Provider = "s3"
	if err := db.SaveSession("mnt-1", s); err != nil {
		t.Fatalf("SaveSession: %v", err)
	}
	if got, err := db.LoadSession("mnt-1", "a/b.bin", 12_000_000); err != nil || got == nil {
		t.Fatalf("LoadSession (valid row): got=%v err=%v, want the session", got, err)
	}
	// Corrupt the row in place: drop the last part, so the
	// sizes no longer sum to the file size.
	if _, err := db.SQL.Exec(`UPDATE upload_sessions SET parts_json = ?
		WHERE mount_id = 'mnt-1' AND ref = 'a/b.bin' AND size = 12000000`,
		`{"sessionId":"s-corrupt","remoteId":"up-1","remoteKey":"","parts":[{"number":1,"size":5000000},{"number":2,"size":5000000}]}`); err != nil {
		t.Fatalf("corrupt parts_json: %v", err)
	}
	if got, err := db.LoadSession("mnt-1", "a/b.bin", 12_000_000); err != nil {
		t.Fatalf("LoadSession (corrupt row): %v, want (nil, nil)", err)
	} else if got != nil {
		t.Fatalf("LoadSession (corrupt row): got a session %+v, want nil (discard and rebuild)", got)
	}
}
