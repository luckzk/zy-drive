// SPDX-License-Identifier: MPL-2.0
package cache

import (
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
)

// UpsertNodes replaces the cached listing of one directory (mount+path
// prefix). Callers pass the full fresh listing; stale rows under the
// same parent are removed in the same transaction.
func (db *DB) UpsertNodes(mountID, parentPath string, nodes []domain.Node) error {
	if db.vaultMount(mountID) {
		return db.upsertVaultNodes(mountID, parentPath, nodes)
	}
	tx, err := db.SQL.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	like := parentPath + "/%"
	if _, err := tx.Exec(`DELETE FROM nodes WHERE mount_id = ? AND path LIKE ? AND path NOT LIKE ?`,
		mountID, like, like+"/%"); err != nil {
		return fmt.Errorf("cache: clear nodes: %w", err)
	}
	stmt, err := tx.Prepare(`INSERT INTO nodes
		(mount_id, path, ref, is_dir, size, mod_time, hash, hash_kind, mime,
			storage_class, created_at, shared, thumb_url, stable_id, indexed_at,
			web_url, shared_read_only, not_downloadable)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(mount_id, path) DO UPDATE SET
		ref=excluded.ref, is_dir=excluded.is_dir, size=excluded.size,
		mod_time=excluded.mod_time, hash=excluded.hash,
		hash_kind=excluded.hash_kind, mime=excluded.mime,
		storage_class=excluded.storage_class,
		created_at=excluded.created_at, shared=excluded.shared,
		thumb_url=excluded.thumb_url, stable_id=excluded.stable_id,
		indexed_at=excluded.indexed_at, web_url=excluded.web_url,
		shared_read_only=excluded.shared_read_only,
		not_downloadable=excluded.not_downloadable`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	// S8: every (re-)indexed row is stamped with the write time,
	// so the UI can say how fresh the local index is — and a row
	// whose stamp never advances is a row whose directory was
	// never re-browsed.
	now := time.Now().UTC().Format(time.RFC3339)
	for _, n := range nodes {
		if _, err := stmt.Exec(mountID, n.Path, n.Ref, boolToInt(n.IsDir), n.Size,
			// E9: full precision (RFC3339Nano), not seconds — a
			// live node with sub-second ModTime must round-trip
			// exactly or the first refresh swaps the object.
			n.ModTime.UTC().Format(time.RFC3339Nano), n.Hash, n.HashKind, n.Mime,
			n.StorageClass, n.CreatedAt, boolToInt(n.Shared), n.ThumbURL, n.StableID, now,
			n.WebURL, boolToInt(n.SharedReadOnly), boolToInt(n.NotDownloadable)); err != nil {
			return fmt.Errorf("cache: upsert node %s: %w", n.Path, err)
		}
	}
	return tx.Commit()
}

// IndexUpdatedAt returns the newest indexed_at stamp for a mount —
// the last time any directory of that mount was (re-)indexed — or
// the zero time when the mount has no indexed rows (never browsed
// or scanned, or indexed before the v53 stamp existed).
func (db *DB) IndexUpdatedAt(mountID string) (time.Time, error) {
	var s sql.NullString
	err := db.SQL.QueryRow(`SELECT MAX(indexed_at) FROM nodes WHERE mount_id = ?`,
		mountID).Scan(&s)
	if err != nil {
		return time.Time{}, fmt.Errorf("cache: index updated at: %w", err)
	}
	if !s.Valid || s.String == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339, s.String)
	if err != nil {
		return time.Time{}, fmt.Errorf("cache: index updated at: %w", err)
	}
	return t, nil
}

// DeleteIndexedNode removes one cached row — and, for a folder,
// everything indexed under it — after a delete, rename or move,
// so a moved or deleted file stops matching local search before
// its old parent is re-browsed (S8). refOrPath is the driver ref:
// a path for every provider except Drive (a stable ID there), so
// both the ref and the path columns are matched. A Drive folder
// delete removes the folder row itself by ref; its children's rows
// (different IDs, bare-name paths) are only cleared when their
// parent is re-browsed — the driver reports no parent path for
// them, so there is nothing exact to match on.
func (db *DB) DeleteIndexedNode(mountID, refOrPath string) error {
	if db.vaultMount(mountID) {
		return db.deleteIndexedVaultNode(mountID, refOrPath)
	}
	trimmed := strings.Trim(refOrPath, "/")
	if trimmed == "" {
		// The root itself: nothing to remove (the root row, if
		// any, is the mount, not an indexed child). Without this
		// guard the "/%" patterns below would wipe the mount.
		return nil
	}
	pathed := "/" + trimmed
	if _, err := db.SQL.Exec(`DELETE FROM nodes WHERE mount_id = ?
		AND (path = ? OR path LIKE ? OR ref = ? OR ref LIKE ?)`,
		mountID, pathed, pathed+"/%", trimmed, trimmed+"/%"); err != nil {
		return fmt.Errorf("cache: delete indexed node %s: %w", refOrPath, err)
	}
	return nil
}

// parseModTime reads a mod_time written by either format: new rows
// are RFC3339Nano, rows written before v0.25.0 are RFC3339 seconds.
// A value that parses as neither is treated as unknown (zero time),
// never as an error — a bad timestamp must not lose the listing.
func parseModTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t
	}
	return time.Time{}
}

// ListCached returns the cached children of a directory for instant
// rendering; the app layer refreshes in the background afterwards.
func (db *DB) ListCached(mountID, parentPath string) ([]domain.Node, error) {
	if db.vaultMount(mountID) {
		return db.listCachedVault(mountID, parentPath)
	}
	rows, err := db.SQL.Query(`SELECT path, ref, is_dir, size, mod_time, hash, hash_kind, mime,
		storage_class, created_at, shared, thumb_url, stable_id,
		web_url, shared_read_only, not_downloadable
		FROM nodes WHERE mount_id = ? AND path LIKE ? AND path NOT LIKE ?
		ORDER BY is_dir DESC, path ASC`,
		mountID, parentPath+"/%", parentPath+"/%/%")
	if err != nil {
		return nil, fmt.Errorf("cache: list cached: %w", err)
	}
	defer rows.Close()
	var out []domain.Node
	for rows.Next() {
		var n domain.Node
		var isDir int
		var modTime string
		var shared, sharedReadOnly, notDownloadable int
		if err := rows.Scan(&n.Path, &n.Ref, &isDir, &n.Size, &modTime, &n.Hash, &n.HashKind, &n.Mime,
			&n.StorageClass, &n.CreatedAt, &shared, &n.ThumbURL, &n.StableID,
			&n.WebURL, &sharedReadOnly, &notDownloadable); err != nil {
			return nil, err
		}
		n.IsDir = isDir != 0
		n.Shared = shared != 0
		n.SharedReadOnly = sharedReadOnly != 0
		n.NotDownloadable = notDownloadable != 0
		n.ModTime = parseModTime(modTime)
		n.Name = baseName(n.Path)
		out = append(out, n)
	}
	return out, rows.Err()
}

// PutIDMap stores one path->ref mapping for ID-based drivers.
func (db *DB) PutIDMap(mountID, path, ref string) error {
	if db.vaultMount(mountID) {
		sealed, err := db.sealField(mountID, ref)
		if err != nil {
			return err
		}
		path, ref = db.refToken(mountID, path), sealed
	}
	_, err := db.SQL.Exec(`INSERT INTO idmap (mount_id, path, ref) VALUES (?, ?, ?)
		ON CONFLICT(mount_id, path) DO UPDATE SET ref=excluded.ref`,
		mountID, path, ref)
	return err
}

// RefForPath resolves a display path to a driver ref (ID-based clouds).
func (db *DB) RefForPath(mountID, path string) (string, error) {
	var ref string
	err := db.SQL.QueryRow(`SELECT ref FROM idmap WHERE mount_id = ? AND path = ?`,
		mountID, db.refToken(mountID, path)).Scan(&ref)
	if err == sql.ErrNoRows {
		if db.vaultMount(mountID) {
			return "", fmt.Errorf("cache: no ref for vault path")
		}
		return "", fmt.Errorf("cache: no ref for path %s", path)
	}
	if err != nil {
		return "", err
	}
	return db.openField(mountID, ref)
}

// SaveCursor stores a delta cursor for a mount.
func (db *DB) SaveCursor(mountID, cursor string) error {
	_, err := db.SQL.Exec(`INSERT INTO cursors (mount_id, cursor, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(mount_id) DO UPDATE SET cursor=excluded.cursor, updated_at=excluded.updated_at`,
		mountID, cursor, time.Now().UTC().Format(time.RFC3339))
	return err
}

// LoadCursor returns the stored delta cursor, or "" when none exists.
func (db *DB) LoadCursor(mountID string) (string, error) {
	var cursor string
	err := db.SQL.QueryRow(`SELECT cursor FROM cursors WHERE mount_id = ?`, mountID).Scan(&cursor)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return cursor, err
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func baseName(p string) string {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] == '/' {
			return p[i+1:]
		}
	}
	return p
}
