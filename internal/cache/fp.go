// SPDX-License-Identifier: MPL-2.0
package cache

// fp.go — File Provider persistence (v0.73.0, migration v79):
// fp_domains (one Finder location per mount), fp_items (the
// surrogate-ID metadata the extension enumerates), the
// change-feed log with per-consumer offsets, discoverer
// cursors and the staging-task registry. Business rules live
// in internal/fpapi, internal/changefeed and internal/app;
// this file only stores and retrieves (plan §3).

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/luckzk/zy-drive/internal/logredact"
)

// FPDomain is one registered (or formerly registered) File
// Provider domain. The row survives the switch being turned
// off so re-enabling reuses the same domain UUID and the
// fp_items surrogate IDs (plan §6.3); it is deleted only with
// the mount or an FP data reset.
type FPDomain struct {
	DomainID    string
	MountID     string
	DisplayName string
	// State: off / enabling / on / auth_expired /
	// daemon_offline / error / on_readonly (plan §6.1). The
	// persisted value is the last known state; daemon_offline
	// and on_readonly are also derived live by the app layer.
	State     string
	Token     string // loopback bearer token, never logged
	LastError string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// FPItem is one known item in a domain: the surrogate ID the
// extension sees plus the driver ref/stable ID that never
// leaves the daemon (architecture §3.2).
type FPItem struct {
	DomainID  string
	ItemID    string // surrogate UUID; root is "root:<domainId>", not a row
	ParentID  string // surrogate ID of the parent; "" = root
	StableID  string
	Ref       string
	ParentRef string
	Name      string
	IsDir     bool
	Size      int64
	ModTime   string // RFC3339, "" unknown
	Hash      string
	HashKind  string
	Mime      string
	Version   string // current remote version (eTag/revision)
	// BaseVersion/BaseHash are the version/hash at the last
	// materialisation or successful upload — the conditional
	// write precondition and the hash-skip comparison point
	// (plan §3.2). Remote changes never update them.
	BaseVersion string
	BaseHash    string
	// KnownScope: enumerated / materialized / pinned.
	KnownScope string
	Deleted    bool // tombstone
	UpdatedAt  time.Time
}

// ChangeEntry is one row of the change-feed log. Seq is
// per-mount monotonic from 1; FP anchors are seq values.
type ChangeEntry struct {
	MountID   string
	Seq       int64
	ItemID    string // surrogate ID when known, else ""
	Ref       string
	ParentRef string
	StableID  string
	Kind      string // upsert / delete / rename
	Name      string
	IsDir     bool
	Size      int64
	ModTime   string
	Hash      string
	HashKind  string
	Mime      string
	Version   string
	Origin    string // remote / fp / sync / ui
	CreatedAt time.Time
}

// FPStagingTask is one download/upload task row (plan §2.4/§3.3).
type FPStagingTask struct {
	TaskID         string
	DomainID       string
	ItemID         string
	Direction      string // download / upload
	StagingPath    string // relative to the staging root
	State          string // running / done / failed
	BytesTotal     int64
	BytesDone      int64
	IdempotencyKey string
	ErrorCode      string
	ErrorMessage   string
	Skipped        bool
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

func fpNow() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func parseFPTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, s)
	return t
}

// --- fp_domains ---

func (db *DB) UpsertFPDomain(d *FPDomain) error {
	now := fpNow()
	if d.CreatedAt.IsZero() {
		d.CreatedAt = parseFPTime(now)
	}
	_, err := db.SQL.Exec(`INSERT INTO fp_domains
		(domain_id, mount_id, display_name, state, token, last_error, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(domain_id) DO UPDATE SET
			mount_id=excluded.mount_id, display_name=excluded.display_name,
			state=excluded.state, token=excluded.token,
			last_error=excluded.last_error, updated_at=excluded.updated_at`,
		d.DomainID, d.MountID, d.DisplayName, d.State, d.Token, logredact.Redact(d.LastError),
		d.CreatedAt.UTC().Format(time.RFC3339Nano), now)
	if err != nil {
		return fmt.Errorf("cache: upsert fp domain: %w", err)
	}
	d.UpdatedAt = parseFPTime(now)
	return nil
}

func scanFPDomain(row interface{ Scan(...any) error }) (*FPDomain, error) {
	var d FPDomain
	var created, updated string
	err := row.Scan(&d.DomainID, &d.MountID, &d.DisplayName, &d.State,
		&d.Token, &d.LastError, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	d.CreatedAt, d.UpdatedAt = parseFPTime(created), parseFPTime(updated)
	return &d, nil
}

const fpDomainCols = `domain_id, mount_id, display_name, state, token, last_error, created_at, updated_at`

// FPDomainByID returns nil, nil when absent.
func (db *DB) FPDomainByID(domainID string) (*FPDomain, error) {
	return scanFPDomain(db.SQL.QueryRow(
		`SELECT `+fpDomainCols+` FROM fp_domains WHERE domain_id = ?`, domainID))
}

// FPDomainByMount returns nil, nil when the mount never had FP on.
func (db *DB) FPDomainByMount(mountID string) (*FPDomain, error) {
	return scanFPDomain(db.SQL.QueryRow(
		`SELECT `+fpDomainCols+` FROM fp_domains WHERE mount_id = ?`, mountID))
}

func (db *DB) ListFPDomains() ([]*FPDomain, error) {
	rows, err := db.SQL.Query(`SELECT ` + fpDomainCols + ` FROM fp_domains ORDER BY created_at`)
	if err != nil {
		return nil, fmt.Errorf("cache: list fp domains: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []*FPDomain
	for rows.Next() {
		d, err := scanFPDomain(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// DeleteFPDataForMount removes every FP row for a mount
// (domain, items, change log, consumers, feed state,
// staging) — mount deletion and FP reset share this path.
func (db *DB) DeleteFPDataForMount(mountID string) error {
	tx, err := db.SQL.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	stmts := []struct {
		q   string
		arg string
	}{
		{`DELETE FROM fp_staging WHERE domain_id IN (SELECT domain_id FROM fp_domains WHERE mount_id = ?)`, mountID},
		{`DELETE FROM fp_dir_cache WHERE domain_id IN (SELECT domain_id FROM fp_domains WHERE mount_id = ?)`, mountID},
		{`DELETE FROM fp_prefetch_jobs WHERE domain_id IN (SELECT domain_id FROM fp_domains WHERE mount_id = ?)`, mountID},
		{`DELETE FROM fp_prefetch_state WHERE domain_id IN (SELECT domain_id FROM fp_domains WHERE mount_id = ?)`, mountID},
		{`DELETE FROM fp_items WHERE domain_id IN (SELECT domain_id FROM fp_domains WHERE mount_id = ?)`, mountID},
		{`DELETE FROM fp_domains WHERE mount_id = ?`, mountID},
		{`DELETE FROM change_log WHERE mount_id = ?`, mountID},
		{`DELETE FROM change_consumers WHERE mount_id = ?`, mountID},
		{`DELETE FROM change_feed_state WHERE mount_id = ?`, mountID},
	}
	for _, s := range stmts {
		if _, err := tx.Exec(s.q, s.arg); err != nil {
			return fmt.Errorf("cache: delete fp data: %w", err)
		}
	}
	return tx.Commit()
}

// --- fp_items ---

const fpItemCols = `domain_id, item_id, parent_id, stable_id, ref, parent_ref,
	name, is_dir, size, mod_time, hash, hash_kind, mime, version,
	base_version, base_hash, known_scope, deleted, updated_at`

func scanFPItem(row interface{ Scan(...any) error }) (*FPItem, error) {
	var it FPItem
	var isDir, deleted int
	var updated string
	err := row.Scan(&it.DomainID, &it.ItemID, &it.ParentID, &it.StableID,
		&it.Ref, &it.ParentRef, &it.Name, &isDir, &it.Size, &it.ModTime,
		&it.Hash, &it.HashKind, &it.Mime, &it.Version, &it.BaseVersion,
		&it.BaseHash, &it.KnownScope, &deleted, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	it.IsDir, it.Deleted = isDir != 0, deleted != 0
	it.UpdatedAt = parseFPTime(updated)
	return &it, nil
}

func (db *DB) UpsertFPItem(it *FPItem) error {
	if it.KnownScope == "" {
		it.KnownScope = "enumerated"
	}
	_, err := db.SQL.Exec(`INSERT INTO fp_items (`+fpItemCols+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(domain_id, item_id) DO UPDATE SET
			parent_id=excluded.parent_id, stable_id=excluded.stable_id,
			ref=excluded.ref, parent_ref=excluded.parent_ref,
			name=excluded.name, is_dir=excluded.is_dir, size=excluded.size,
			mod_time=excluded.mod_time, hash=excluded.hash,
			hash_kind=excluded.hash_kind, mime=excluded.mime,
			version=excluded.version, base_version=excluded.base_version,
			base_hash=excluded.base_hash, known_scope=excluded.known_scope,
			deleted=excluded.deleted, updated_at=excluded.updated_at`,
		it.DomainID, it.ItemID, it.ParentID, it.StableID, it.Ref, it.ParentRef,
		it.Name, boolInt(it.IsDir), it.Size, it.ModTime, it.Hash, it.HashKind,
		it.Mime, it.Version, it.BaseVersion, it.BaseHash, it.KnownScope,
		boolInt(it.Deleted), fpNow())
	if err != nil {
		return fmt.Errorf("cache: upsert fp item: %w", err)
	}
	return nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// FPItemByID returns nil, nil when absent.
func (db *DB) FPItemByID(domainID, itemID string) (*FPItem, error) {
	return scanFPItem(db.SQL.QueryRow(
		`SELECT `+fpItemCols+` FROM fp_items WHERE domain_id = ? AND item_id = ?`,
		domainID, itemID))
}

// FPItemByStableID matches the rename-proof identity first
// (plan §3.2); empty stableID never matches.
func (db *DB) FPItemByStableID(domainID, stableID string) (*FPItem, error) {
	if stableID == "" {
		return nil, nil
	}
	return scanFPItem(db.SQL.QueryRow(
		`SELECT `+fpItemCols+` FROM fp_items WHERE domain_id = ? AND stable_id = ? AND deleted = 0`,
		domainID, stableID))
}

// FPItemByRef is the fallback match for path-based identity.
func (db *DB) FPItemByRef(domainID, ref string) (*FPItem, error) {
	if ref == "" {
		return nil, nil
	}
	return scanFPItem(db.SQL.QueryRow(
		`SELECT `+fpItemCols+` FROM fp_items WHERE domain_id = ? AND ref = ? AND deleted = 0`,
		domainID, ref))
}

// FPItemByStableIDAny matches including tombstones — the
// changes endpoint needs the row to push the deletion.
func (db *DB) FPItemByStableIDAny(domainID, stableID string) (*FPItem, error) {
	if stableID == "" {
		return nil, nil
	}
	return scanFPItem(db.SQL.QueryRow(
		`SELECT `+fpItemCols+` FROM fp_items WHERE domain_id = ? AND stable_id = ?`,
		domainID, stableID))
}

// FPItemByRefAny is FPItemByStableIDAny for refs.
func (db *DB) FPItemByRefAny(domainID, ref string) (*FPItem, error) {
	if ref == "" {
		return nil, nil
	}
	return scanFPItem(db.SQL.QueryRow(
		`SELECT `+fpItemCols+` FROM fp_items WHERE domain_id = ? AND ref = ?`,
		domainID, ref))
}

// FPChildren returns known (non-deleted) children of a parent
// surrogate ID ("" = root), name-ordered. Root children may
// carry parent_id "" (enumeration) or "root:<domainId>"
// (change-feed reparenting); both spellings match.
func (db *DB) FPChildren(domainID, parentID string) ([]*FPItem, error) {
	if parentID == "" || parentID == "root:"+domainID {
		return db.queryFPItems(
			`SELECT `+fpItemCols+` FROM fp_items
			 WHERE domain_id = ? AND parent_id IN ('', ?) AND deleted = 0
			 ORDER BY is_dir DESC, name`, domainID, "root:"+domainID)
	}
	return db.queryFPItems(
		`SELECT `+fpItemCols+` FROM fp_items
		 WHERE domain_id = ? AND parent_id = ? AND deleted = 0
		 ORDER BY is_dir DESC, name`, domainID, parentID)
}

// FPKnownItems is the working set: every known non-deleted
// item in the domain (plan §5.3 lazy enumeration — this is
// only what the system has already seen, never a full tree).
func (db *DB) FPKnownItems(domainID string) ([]*FPItem, error) {
	return db.queryFPItems(
		`SELECT `+fpItemCols+` FROM fp_items
		 WHERE domain_id = ? AND deleted = 0 ORDER BY parent_id, name`, domainID)
}

// FPAllItems is FPKnownItems plus tombstones: local-copy
// inspection must still recognise a materialised file
// whose cloud copy was deleted (its local edit is exactly
// what must not be thrown away).
func (db *DB) FPAllItems(domainID string) ([]*FPItem, error) {
	return db.queryFPItems(
		`SELECT `+fpItemCols+` FROM fp_items
		 WHERE domain_id = ? ORDER BY parent_id, name`, domainID)
}

func (db *DB) queryFPItems(q string, args ...any) ([]*FPItem, error) {
	rows, err := db.SQL.Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("cache: query fp items: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []*FPItem
	for rows.Next() {
		it, err := scanFPItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// --- change log ---

// AppendChanges appends entries for a mount in one
// transaction, assigning per-mount seq values, and returns
// the new tail seq. Seq assignment is MAX(seq)+1 inside the
// write transaction (plan §3.1).
func (db *DB) AppendChanges(mountID string, entries []ChangeEntry) (int64, error) {
	// Read-then-write transaction: a concurrent writer
	// (prefetch progress, another mount's round) committing
	// between the MAX(seq) read and the insert surfaces as
	// SQLITE_BUSY_SNAPSHOT, which busy_timeout does not
	// retry. Retry the whole append a few times instead of
	// dropping change entries.
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		seq, err := db.appendChangesOnce(mountID, entries)
		if err == nil {
			return seq, nil
		}
		lastErr = err
		if !strings.Contains(err.Error(), "database is locked") {
			return 0, err
		}
		time.Sleep(time.Duration(attempt+1) * 20 * time.Millisecond)
	}
	return 0, lastErr
}

func (db *DB) appendChangesOnce(mountID string, entries []ChangeEntry) (int64, error) {
	tx, err := db.SQL.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	var tail sql.NullInt64
	if err := tx.QueryRow(`SELECT MAX(seq) FROM change_log WHERE mount_id = ?`,
		mountID).Scan(&tail); err != nil {
		return 0, fmt.Errorf("cache: change log tail: %w", err)
	}
	seq := tail.Int64
	now := fpNow()
	for _, e := range entries {
		seq++
		if _, err := tx.Exec(`INSERT INTO change_log
			(mount_id, seq, item_id, ref, parent_ref, stable_id, kind, name,
			 is_dir, size, mod_time, hash, hash_kind, mime, version, origin, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			mountID, seq, e.ItemID, e.Ref, e.ParentRef, e.StableID, e.Kind,
			e.Name, boolInt(e.IsDir), e.Size, e.ModTime, e.Hash, e.HashKind,
			e.Mime, e.Version, originOr(e.Origin), now); err != nil {
			return 0, fmt.Errorf("cache: append change: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return seq, nil
}

func originOr(o string) string {
	if o == "" {
		return "remote"
	}
	return o
}

// ParentRefUnknown is the change_log parent_ref sentinel
// for "the delta feed could not place this item" (Drive
// parent chain gone, OneDrive item without
// parentReference). It must stay distinct from "" (the
// mount root): consumers keep the item's known parent
// instead of re-parenting it to the root (2026-12-25
// audit — EntryFromNode used to collapse both to "").
const ParentRefUnknown = "\x00path-unknown"

// ChangesAfter returns entries with seq > afterSeq (oldest
// first, capped at limit) plus the safe anchor to resume
// from: the last returned entry's seq, or afterSeq when
// the page is empty. It deliberately does NOT return the
// log tail: with more than limit entries pending, jumping
// the anchor to the tail silently dropped every entry
// past the first page — deletions included (2026-12-25
// audit). The caller pages with the returned anchor until
// a short page comes back.
func (db *DB) ChangesAfter(mountID string, afterSeq int64, limit int) ([]ChangeEntry, int64, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	rows, err := db.SQL.Query(`SELECT mount_id, seq, item_id, ref, parent_ref,
		stable_id, kind, name, is_dir, size, mod_time, hash, hash_kind, mime,
		version, origin, created_at FROM change_log
		WHERE mount_id = ? AND seq > ? ORDER BY seq LIMIT ?`, mountID, afterSeq, limit)
	if err != nil {
		return nil, 0, fmt.Errorf("cache: changes after: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []ChangeEntry
	for rows.Next() {
		var e ChangeEntry
		var isDir int
		var created string
		if err := rows.Scan(&e.MountID, &e.Seq, &e.ItemID, &e.Ref, &e.ParentRef,
			&e.StableID, &e.Kind, &e.Name, &isDir, &e.Size, &e.ModTime, &e.Hash,
			&e.HashKind, &e.Mime, &e.Version, &e.Origin, &created); err != nil {
			return nil, 0, err
		}
		e.IsDir = isDir != 0
		e.CreatedAt = parseFPTime(created)
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if len(out) > 0 {
		return out, out[len(out)-1].Seq, nil
	}
	return out, afterSeq, nil
}

// ChangeLogTail is the highest seq for a mount (0 = empty).
func (db *DB) ChangeLogTail(mountID string) (int64, error) {
	var tail sql.NullInt64
	err := db.SQL.QueryRow(`SELECT MAX(seq) FROM change_log WHERE mount_id = ?`,
		mountID).Scan(&tail)
	if err != nil {
		return 0, fmt.Errorf("cache: change log tail: %w", err)
	}
	return tail.Int64, nil
}

// ChangeLogFloor is the lowest retained seq (0 = empty). A
// consumer anchored below floor-1 has missed pruned changes
// and must fall back to full enumeration (anchor_expired).
func (db *DB) ChangeLogFloor(mountID string) (int64, error) {
	var floor sql.NullInt64
	err := db.SQL.QueryRow(`SELECT MIN(seq) FROM change_log WHERE mount_id = ?`,
		mountID).Scan(&floor)
	if err != nil {
		return 0, fmt.Errorf("cache: change log floor: %w", err)
	}
	return floor.Int64, nil
}

// ConsumerOffset returns a consumer's persisted offset
// (0 when never registered).
func (db *DB) ConsumerOffset(mountID, consumerID string) (int64, error) {
	var off sql.NullInt64
	err := db.SQL.QueryRow(`SELECT offset_seq FROM change_consumers
		WHERE mount_id = ? AND consumer_id = ?`, mountID, consumerID).Scan(&off)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("cache: consumer offset: %w", err)
	}
	return off.Int64, nil
}

// SetConsumerOffset advances (never rewinds) a consumer.
func (db *DB) SetConsumerOffset(mountID, consumerID string, seq int64) error {
	_, err := db.SQL.Exec(`INSERT INTO change_consumers
		(mount_id, consumer_id, offset_seq, updated_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(mount_id, consumer_id) DO UPDATE SET
			offset_seq = MAX(offset_seq, excluded.offset_seq),
			updated_at = excluded.updated_at`,
		mountID, consumerID, seq, fpNow())
	if err != nil {
		return fmt.Errorf("cache: set consumer offset: %w", err)
	}
	return nil
}

// PruneChangeLog keeps seq > min(consumer offsets)-1000 and
// at most 30 days; with no consumers it keeps the last 1000
// (plan §3.1). Returns rows deleted.
func (db *DB) PruneChangeLog(mountID string) (int64, error) {
	var minOff sql.NullInt64
	if err := db.SQL.QueryRow(`SELECT MIN(offset_seq) FROM change_consumers
		WHERE mount_id = ?`, mountID).Scan(&minOff); err != nil {
		return 0, fmt.Errorf("cache: prune change log: %w", err)
	}
	tail, err := db.ChangeLogTail(mountID)
	if err != nil {
		return 0, err
	}
	keepFrom := tail - 1000
	if minOff.Valid && minOff.Int64-1000 < keepFrom {
		keepFrom = minOff.Int64 - 1000
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -30).Format(time.RFC3339Nano)
	res, err := db.SQL.Exec(`DELETE FROM change_log WHERE mount_id = ?
		AND (seq <= ? OR created_at < ?)`, mountID, keepFrom, cutoff)
	if err != nil {
		return 0, fmt.Errorf("cache: prune change log: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// --- discoverer state ---

func (db *DB) FeedCursor(mountID string) (string, error) {
	var cur string
	err := db.SQL.QueryRow(`SELECT cursor FROM change_feed_state WHERE mount_id = ?`,
		mountID).Scan(&cur)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("cache: feed cursor: %w", err)
	}
	return cur, nil
}

func (db *DB) SetFeedState(mountID, cursor, lastErr string) error {
	// Redacted here as well as at the changefeed call site:
	// the cache layer is the one place every persisted error
	// text passes, so no future caller can forget. Redact is
	// idempotent. The cursor is functional, stored as-is.
	lastErr = logredact.Redact(lastErr)
	now := fpNow()
	lastOK := ""
	if lastErr == "" {
		lastOK = now
	}
	_, err := db.SQL.Exec(`INSERT INTO change_feed_state
		(mount_id, cursor, last_ok_at, last_err) VALUES (?, ?, ?, ?)
		ON CONFLICT(mount_id) DO UPDATE SET cursor = excluded.cursor,
			last_ok_at = CASE WHEN excluded.last_ok_at <> '' THEN excluded.last_ok_at ELSE last_ok_at END,
			last_err = excluded.last_err`,
		mountID, cursor, lastOK, lastErr)
	if err != nil {
		return fmt.Errorf("cache: set feed state: %w", err)
	}
	return nil
}

// --- staging tasks ---

func (db *DB) InsertFPStagingTask(t *FPStagingTask) error {
	now := fpNow()
	if t.State == "" {
		t.State = "running"
	}
	_, err := db.SQL.Exec(`INSERT INTO fp_staging
		(task_id, domain_id, item_id, direction, staging_path, state,
		 bytes_total, bytes_done, idempotency_key, error_code,
		 error_message, skipped, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		t.TaskID, t.DomainID, t.ItemID, t.Direction, t.StagingPath, t.State,
		t.BytesTotal, t.BytesDone, t.IdempotencyKey, t.ErrorCode,
		logredact.Redact(t.ErrorMessage), boolInt(t.Skipped), now, now)
	if err != nil {
		return fmt.Errorf("cache: insert fp staging task: %w", err)
	}
	t.CreatedAt, t.UpdatedAt = parseFPTime(now), parseFPTime(now)
	return nil
}

const fpStagingCols = `task_id, domain_id, item_id, direction, staging_path,
	state, bytes_total, bytes_done, idempotency_key, error_code,
	error_message, skipped, created_at, updated_at`

func scanFPStaging(row interface{ Scan(...any) error }) (*FPStagingTask, error) {
	var t FPStagingTask
	var skipped int
	var created, updated string
	err := row.Scan(&t.TaskID, &t.DomainID, &t.ItemID, &t.Direction,
		&t.StagingPath, &t.State, &t.BytesTotal, &t.BytesDone,
		&t.IdempotencyKey, &t.ErrorCode, &t.ErrorMessage, &skipped,
		&created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	t.Skipped = skipped != 0
	t.CreatedAt, t.UpdatedAt = parseFPTime(created), parseFPTime(updated)
	return &t, nil
}

// FPStagingTaskByID returns nil, nil when absent.
func (db *DB) FPStagingTaskByID(taskID string) (*FPStagingTask, error) {
	return scanFPStaging(db.SQL.QueryRow(
		`SELECT `+fpStagingCols+` FROM fp_staging WHERE task_id = ?`, taskID))
}

// FPStagingTaskByIdempotencyKey returns the original task
// for a repeated POST (plan §2.4), nil when none.
func (db *DB) FPStagingTaskByIdempotencyKey(domainID, key string) (*FPStagingTask, error) {
	if key == "" {
		return nil, nil
	}
	return scanFPStaging(db.SQL.QueryRow(
		`SELECT `+fpStagingCols+` FROM fp_staging
		 WHERE domain_id = ? AND idempotency_key = ?`, domainID, key))
}

// FPRunningDownload returns the in-flight download task for
// an item, so a second fetch joins it instead of re-downloading.
func (db *DB) FPRunningDownload(domainID, itemID string) (*FPStagingTask, error) {
	return scanFPStaging(db.SQL.QueryRow(
		`SELECT `+fpStagingCols+` FROM fp_staging
		 WHERE domain_id = ? AND item_id = ? AND direction = 'download'
		   AND state = 'running' ORDER BY created_at LIMIT 1`, domainID, itemID))
}

// CountFPRunningUploads counts mount uploads in flight
// right now (state='running'). The exit summary reads it in
// embedded mode, where quitting kills those uploads; with
// the resident helper they survive and are not counted.
func (db *DB) CountFPRunningUploads() (int, error) {
	var n int
	err := db.SQL.QueryRow(`SELECT COUNT(*) FROM fp_staging
		WHERE direction = 'upload' AND state = 'running'`).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("cache: count fp running uploads: %w", err)
	}
	return n, nil
}

// FPUnfinishedUploads counts upload tasks for a domain
// whose edit may not have reached the cloud: still running,
// or failed with no later successful upload of the same
// item. 删本地副本 consults it before removing the local
// copy that holds those edits. A failed row superseded by
// a later done row is history, not an unuploaded edit.
// CountFPRunningTransfers counts mount uploads and
// downloads in flight right now. The resident helper
// waits for zero before idle-exiting after the last mount
// is switched off, so it never kills a transfer mid-save.
func (db *DB) CountFPRunningTransfers() (int, error) {
	var n int
	err := db.SQL.QueryRow(`SELECT COUNT(*) FROM fp_staging
		WHERE state = 'running'`).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("cache: count fp running transfers: %w", err)
	}
	return n, nil
}

func (db *DB) FPUnfinishedUploads(domainID string) (int, error) {
	var n int
	err := db.SQL.QueryRow(`SELECT COUNT(*) FROM fp_staging t
		WHERE t.domain_id = ? AND t.direction = 'upload'
		  AND (t.state = 'running'
		    OR (t.state = 'failed' AND NOT EXISTS (
		      SELECT 1 FROM fp_staging d
		      WHERE d.domain_id = t.domain_id
		        AND d.direction = 'upload' AND d.state = 'done'
		        AND d.item_id = t.item_id AND d.item_id <> ''
		        AND d.updated_at >= t.updated_at)))`,
		domainID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("cache: count unfinished fp uploads: %w", err)
	}
	return n, nil
}

func (db *DB) UpdateFPStagingTask(t *FPStagingTask) error {
	// item_id must be written too: a brand-new file's upload
	// task is inserted without one and only learns the
	// surrogate ID in runUpload's ensureItem — without this
	// the done task reported no item to the extension.
	_, err := db.SQL.Exec(`UPDATE fp_staging SET item_id = ?, staging_path = ?, state = ?,
		bytes_total = ?, bytes_done = ?, error_code = ?, error_message = ?,
		skipped = ?, updated_at = ? WHERE task_id = ?`,
		t.ItemID, t.StagingPath, t.State, t.BytesTotal, t.BytesDone, t.ErrorCode,
		logredact.Redact(t.ErrorMessage), boolInt(t.Skipped), fpNow(), t.TaskID)
	if err != nil {
		return fmt.Errorf("cache: update fp staging task: %w", err)
	}
	return nil
}

// SweepFPStaging marks leftover running tasks failed (daemon
// restart) and deletes terminal rows older than 24h,
// returning the staging paths of deleted rows for file
// cleanup (plan §3.3).
func (db *DB) SweepFPStaging() ([]string, error) {
	if _, err := db.SQL.Exec(`UPDATE fp_staging SET state = 'failed',
		error_code = 'internal', error_message = '操作中断，请重试',
		updated_at = ? WHERE state = 'running'`, fpNow()); err != nil {
		return nil, fmt.Errorf("cache: sweep fp staging: %w", err)
	}
	cutoff := time.Now().UTC().Add(-24 * time.Hour).Format(time.RFC3339Nano)
	rows, err := db.SQL.Query(`SELECT staging_path FROM fp_staging
		WHERE state <> 'running' AND updated_at < ?`, cutoff)
	if err != nil {
		return nil, fmt.Errorf("cache: sweep fp staging: %w", err)
	}
	var paths []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err == nil && p != "" {
			paths = append(paths, p)
		}
	}
	_ = rows.Close()
	if _, err := db.SQL.Exec(`DELETE FROM fp_staging
		WHERE state <> 'running' AND updated_at < ?`, cutoff); err != nil {
		return paths, fmt.Errorf("cache: sweep fp staging: %w", err)
	}
	return paths, nil
}

// --- directory metadata cache (v81) ---

// FPDirCache is one folder whose complete children listing
// is stored locally (the children themselves are fp_items
// rows with this ParentID). ParentID "" is the root.
// Stale means a change touched the folder after CachedAt
// and a refresh is owed; enumeration still serves the
// cached listing first (stale-while-revalidate).
type FPDirCache struct {
	DomainID  string
	ParentID  string
	ParentRef string
	ItemCount int
	Stale     bool
	// StaleGen increments on every stale mark. A refresh
	// captures it before listing; if it advanced while the
	// provider List was in flight, the snapshot predates a
	// remote change and must not clear the stale flag
	// (audit item 5: change during refresh was swallowed).
	StaleGen int64
	CachedAt time.Time
}

// NormalizeFPParentID folds the root spellings ("",
// "root:<domainId>") to "".
func NormalizeFPParentID(domainID, parentID string) string {
	if parentID == "root:"+domainID {
		return ""
	}
	return parentID
}

func scanFPDirCache(row interface{ Scan(...any) error }) (*FPDirCache, error) {
	var c FPDirCache
	var stale int
	var cached string
	err := row.Scan(&c.DomainID, &c.ParentID, &c.ParentRef,
		&c.ItemCount, &stale, &cached, &c.StaleGen)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	c.Stale = stale != 0
	c.CachedAt = parseFPTime(cached)
	return &c, nil
}

const fpDirCacheCols = `domain_id, parent_id, parent_ref, item_count, stale, cached_at, stale_gen`

// FPDirCacheGet returns nil, nil when the folder has no
// cached listing.
func (db *DB) FPDirCacheGet(domainID, parentID string) (*FPDirCache, error) {
	return scanFPDirCache(db.SQL.QueryRow(
		`SELECT `+fpDirCacheCols+` FROM fp_dir_cache
		 WHERE domain_id = ? AND parent_id = ?`,
		domainID, NormalizeFPParentID(domainID, parentID)))
}

// FPDirCachePut records a freshly fetched complete listing.
func (db *DB) FPDirCachePut(c *FPDirCache) error {
	_, err := db.FPDirCachePutGen(c, -1)
	return err
}

// FPDirCachePutGen is FPDirCachePut for a listing fetched
// against stale generation gen (captured before the List;
// -1 = unconditional). When the stored generation has
// advanced past gen, a change was marked stale while the
// List was in flight: the listing is stored (it is still
// the newest snapshot we have) but stale stays set so the
// folder is refreshed again instead of the change being
// swallowed by the older snapshot. Returns whether stale
// was preserved that way.
func (db *DB) FPDirCachePutGen(c *FPDirCache, gen int64) (bool, error) {
	c.ParentID = NormalizeFPParentID(c.DomainID, c.ParentID)
	if _, err := db.SQL.Exec(`INSERT INTO fp_dir_cache
		(domain_id, parent_id, parent_ref, item_count, stale, cached_at, stale_gen)
		VALUES (?, ?, ?, ?, 0, ?, 0)
		ON CONFLICT(domain_id, parent_id) DO UPDATE SET
			parent_ref=excluded.parent_ref, item_count=excluded.item_count,
			stale=CASE WHEN ? >= 0 AND stale_gen > ? THEN 1 ELSE 0 END,
			cached_at=excluded.cached_at`,
		c.DomainID, c.ParentID, c.ParentRef, c.ItemCount, fpNow(), gen, gen); err != nil {
		return false, fmt.Errorf("cache: put fp dir cache: %w", err)
	}
	if gen < 0 {
		return false, nil
	}
	row, err := db.FPDirCacheGet(c.DomainID, c.ParentID)
	if err != nil || row == nil {
		return false, err
	}
	return row.Stale && row.StaleGen > gen, nil
}

// FPDirCacheMarkStale flags folders for refresh without
// dropping their cached listing.
func (db *DB) FPDirCacheMarkStale(domainID string, parentIDs ...string) error {
	for _, pid := range parentIDs {
		if _, err := db.SQL.Exec(`UPDATE fp_dir_cache
			SET stale = 1, stale_gen = stale_gen + 1
			WHERE domain_id = ? AND parent_id = ?`,
			domainID, NormalizeFPParentID(domainID, pid)); err != nil {
			return fmt.Errorf("cache: mark fp dir cache stale: %w", err)
		}
	}
	return nil
}

// FPDirCacheMarkStaleByParentRef flags the folder whose
// stored parent_ref matches (change-feed entries name
// parents by display path / ref, not surrogate ID).
func (db *DB) FPDirCacheMarkStaleByParentRef(domainID, parentRef string) error {
	_, err := db.SQL.Exec(`UPDATE fp_dir_cache
		SET stale = 1, stale_gen = stale_gen + 1
		WHERE domain_id = ? AND parent_ref = ?`, domainID, parentRef)
	if err != nil {
		return fmt.Errorf("cache: mark fp dir cache stale by ref: %w", err)
	}
	return nil
}

// FPDirCacheMarkAllStale flags every cached folder of a
// domain for refresh, returning how many. Used when the
// delta cursor dies and the feed re-baselines: changes in
// the gap are unknowable, so no cached listing may keep
// claiming freshness — the calibration round re-lists the
// whole tree (listings stay served stale-first meanwhile).
func (db *DB) FPDirCacheMarkAllStale(domainID string) (int, error) {
	// Every row's generation advances, already-stale ones
	// included: a refresh in flight against any of them
	// must not clear the mark with its older snapshot.
	res, err := db.SQL.Exec(`UPDATE fp_dir_cache
		SET stale = 1, stale_gen = stale_gen + 1
		WHERE domain_id = ?`, domainID)
	if err != nil {
		return 0, fmt.Errorf("cache: mark all fp dir cache stale: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// FPDirCacheSetItemCount updates a cached folder's item
// count in place without touching freshness: a local
// create/delete already updated the item rows the listing
// is served from, so only the count is owed.
func (db *DB) FPDirCacheSetItemCount(domainID, parentID string, count int) error {
	_, err := db.SQL.Exec(`UPDATE fp_dir_cache SET item_count = ?
		WHERE domain_id = ? AND parent_id = ?`,
		count, domainID, NormalizeFPParentID(domainID, parentID))
	if err != nil {
		return fmt.Errorf("cache: set fp dir cache item count: %w", err)
	}
	return nil
}

// FPDirCacheUpdateParentRef rewrites a cached folder's
// stored ref after a local rename/move, without marking
// the listing stale: its children did not change.
func (db *DB) FPDirCacheUpdateParentRef(domainID, parentID, parentRef string) error {
	_, err := db.SQL.Exec(`UPDATE fp_dir_cache SET parent_ref = ?
		WHERE domain_id = ? AND parent_id = ?`,
		parentRef, domainID, NormalizeFPParentID(domainID, parentID))
	if err != nil {
		return fmt.Errorf("cache: update fp dir cache parent ref: %w", err)
	}
	return nil
}

// FPDirCacheList returns every cached folder of a domain,
// shallowest (root) first — the prefetch frontier source.
func (db *DB) FPDirCacheList(domainID string) ([]*FPDirCache, error) {
	rows, err := db.SQL.Query(`SELECT `+fpDirCacheCols+`
		FROM fp_dir_cache WHERE domain_id = ? ORDER BY parent_id`, domainID)
	if err != nil {
		return nil, fmt.Errorf("cache: list fp dir cache: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []*FPDirCache
	for rows.Next() {
		c, err := scanFPDirCache(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// FPDirCacheStats is the Settings-page view: how many
// folders / items are cached and the approximate metadata
// footprint (sum of stored text lengths; file contents are
// never part of this cache).
type FPDirCacheStats struct {
	Dirs  int
	Items int
	Bytes int64
}

func (db *DB) FPDirCacheStats(domainID string) (FPDirCacheStats, error) {
	var st FPDirCacheStats
	err := db.SQL.QueryRow(`SELECT COUNT(*), COALESCE(SUM(item_count),0)
		FROM fp_dir_cache WHERE domain_id = ?`, domainID).Scan(&st.Dirs, &st.Items)
	if err != nil {
		return st, fmt.Errorf("cache: fp dir cache stats: %w", err)
	}
	var b sql.NullInt64
	err = db.SQL.QueryRow(`SELECT SUM(LENGTH(name)+LENGTH(ref)+LENGTH(parent_ref)
		+LENGTH(stable_id)+LENGTH(hash)+LENGTH(mime)+LENGTH(version)+64)
		FROM fp_items WHERE domain_id = ? AND deleted = 0`, domainID).Scan(&b)
	if err != nil {
		return st, fmt.Errorf("cache: fp dir cache stats: %w", err)
	}
	st.Bytes = b.Int64
	return st, nil
}

// FPDirCacheDelete drops one folder's cached listing
// (folder gone remotely; prefetch must not retry it
// forever or pending never drains).
func (db *DB) FPDirCacheDelete(domainID, parentID string) error {
	_, err := db.SQL.Exec(`DELETE FROM fp_dir_cache
		WHERE domain_id = ? AND parent_id = ?`,
		domainID, NormalizeFPParentID(domainID, parentID))
	if err != nil {
		return fmt.Errorf("cache: delete fp dir cache: %w", err)
	}
	return nil
}

// SetFPDomainLastError updates only last_error (prefetch
// anomaly warnings surface in Settings through it without
// touching state/token).
func (db *DB) SetFPDomainLastError(domainID, msg string) error {
	_, err := db.SQL.Exec(`UPDATE fp_domains SET last_error = ?, updated_at = ?
		WHERE domain_id = ?`, logredact.Redact(msg), fpNow(), domainID)
	if err != nil {
		return fmt.Errorf("cache: set fp domain last error: %w", err)
	}
	return nil
}

// FPDirCachePendingDirs counts folders still owed a fresh
// listing: the root plus every known folder with no cache
// row, a stale row, or a row older than staleBefore. It is
// the honest progress denominator the Settings page shows
// while a big drive warms its whole tree (the frontier
// grows as BFS discovers folders, then drains to zero).
func (db *DB) FPDirCachePendingDirs(domainID string, staleBefore time.Time) (int, error) {
	cutoff := staleBefore.UTC().Format(time.RFC3339Nano)
	var pending int
	err := db.SQL.QueryRow(`
		SELECT
		  (SELECT COUNT(*) FROM (SELECT 1) WHERE NOT EXISTS (
		     SELECT 1 FROM fp_dir_cache
		     WHERE domain_id = ? AND parent_id = ''
		       AND stale = 0 AND cached_at >= ?))
		+ (SELECT COUNT(*) FROM fp_items i
		   WHERE i.domain_id = ? AND i.is_dir = 1 AND i.deleted = 0
		     AND NOT EXISTS (
		       SELECT 1 FROM fp_dir_cache c
		       WHERE c.domain_id = i.domain_id AND c.parent_id = i.item_id
		         AND c.stale = 0 AND c.cached_at >= ?))`,
		domainID, cutoff, domainID, cutoff).Scan(&pending)
	if err != nil {
		return 0, fmt.Errorf("cache: fp dir cache pending: %w", err)
	}
	return pending, nil
}

// ClearFPDirCache drops cached listings and enumerated-only
// item rows. Materialized/pinned items and their ancestor
// folders survive (their surrogate IDs back downloaded
// local copies); everything else re-enumerates on demand.
func (db *DB) ClearFPDirCache(domainID string) error {
	items, err := db.FPKnownItems(domainID)
	if err != nil {
		return err
	}
	keep := map[string]bool{}
	byID := map[string]*FPItem{}
	for _, it := range items {
		byID[it.ItemID] = it
	}
	for _, it := range items {
		if it.KnownScope == "enumerated" || it.KnownScope == "" {
			continue
		}
		for cur := it; cur != nil && !keep[cur.ItemID]; {
			keep[cur.ItemID] = true
			cur = byID[NormalizeFPParentID(domainID, cur.ParentID)]
		}
	}
	tx, err := db.SQL.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`DELETE FROM fp_dir_cache WHERE domain_id = ?`, domainID); err != nil {
		return fmt.Errorf("cache: clear fp dir cache: %w", err)
	}
	// Clearing the cache restarts acquisition from scratch:
	// the old round's queue/progress would claim folders are
	// done that no longer have listings.
	if _, err := tx.Exec(`DELETE FROM fp_prefetch_jobs WHERE domain_id = ?`, domainID); err != nil {
		return fmt.Errorf("cache: clear fp dir cache: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM fp_prefetch_state WHERE domain_id = ?`, domainID); err != nil {
		return fmt.Errorf("cache: clear fp dir cache: %w", err)
	}
	for _, it := range items {
		if keep[it.ItemID] {
			continue
		}
		if _, err := tx.Exec(`DELETE FROM fp_items
			WHERE domain_id = ? AND item_id = ?`, domainID, it.ItemID); err != nil {
			return fmt.Errorf("cache: clear fp dir cache: %w", err)
		}
	}
	return tx.Commit()
}
