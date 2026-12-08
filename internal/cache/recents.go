// SPDX-License-Identifier: MPL-2.0
package cache

import (
	"fmt"
	"time"
)

// recents.go — the local "recently used" table (v0.32.0,
// migration v55). Same desktop-only discipline as favorites:
// one row per file the user personally touched, keyed by
// (mount_id, ref). Only these actions write here — open,
// preview, upload, download, rename (see
// internal/app/recents.go); sync runs never write, so the list
// is "what you did", not "what the machine did". A repeat touch
// upserts the row and moves it to the top.

// RecentKind names the user action a recents row records.
type RecentKind string

const (
	RecentOpen     RecentKind = "open"
	RecentPreview  RecentKind = "preview"
	RecentUpload   RecentKind = "upload"
	RecentDownload RecentKind = "download"
	RecentRename   RecentKind = "rename"
)

// Recent is one recently-touched file as stored.
type Recent struct {
	MountID      string
	Ref          string
	Name         string
	Kind         RecentKind
	Size         int64
	IsDir        bool
	LastOpenedAt time.Time
}

// RecordRecent upserts one recent row: a file touched again
// keeps its row and moves to the top (last_opened_at = now).
// recentPayload is the sealed form of a vault recent row
// (v0.71.0): stored in the name column; ref holds the token.
type recentPayload struct {
	Ref  string `json:"ref"`
	Name string `json:"name"`
}

func (db *DB) RecordRecent(mountID, ref, name string, kind RecentKind, size int64, isDir bool) error {
	if mountID == "" || ref == "" {
		return fmt.Errorf("cache: recent needs a mount and a ref")
	}
	if db.vaultMount(mountID) {
		sealed, err := db.sealPayload(mountID, recentPayload{Ref: ref, Name: name})
		if err != nil {
			return fmt.Errorf("cache: seal recent: %w", err)
		}
		ref, name = db.refToken(mountID, ref), sealed
	}
	if kind == "" {
		kind = RecentOpen
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := db.SQL.Exec(`INSERT INTO recents
		(mount_id, ref, name, kind, size, is_dir, last_opened_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(mount_id, ref) DO UPDATE SET
		name=excluded.name, kind=excluded.kind, size=excluded.size,
		is_dir=excluded.is_dir, last_opened_at=excluded.last_opened_at`,
		mountID, ref, name, string(kind), size, boolToInt(isDir), now)
	if err != nil {
		return fmt.Errorf("cache: record recent: %w", err)
	}
	return nil
}

// ListRecents returns the newest recents, most recently touched
// first, at most limit rows (limit <= 0 means 50, the page size).
func (db *DB) ListRecents(limit int) ([]Recent, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := db.SQL.Query(`SELECT mount_id, ref, name, kind, size, is_dir, last_opened_at
		FROM recents ORDER BY last_opened_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("cache: list recents: %w", err)
	}
	defer rows.Close()
	var out []Recent
	for rows.Next() {
		var r Recent
		var isDir int
		var kind string
		var openedAt string
		if err := rows.Scan(&r.MountID, &r.Ref, &r.Name, &kind, &r.Size, &isDir, &openedAt); err != nil {
			return nil, fmt.Errorf("cache: list recents: %w", err)
		}
		if db.vaultMount(r.MountID) {
			var payload recentPayload
			if ok, err := db.openPayload(r.MountID, r.Name, &payload); err != nil {
				return nil, err
			} else if ok {
				r.Ref, r.Name = payload.Ref, payload.Name
			}
		}
		r.Kind = RecentKind(kind)
		r.IsDir = isDir != 0
		if t, err := time.Parse(time.RFC3339Nano, openedAt); err == nil {
			r.LastOpenedAt = t
		} else if t, err := time.Parse(time.RFC3339, openedAt); err == nil {
			r.LastOpenedAt = t
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("cache: list recents: %w", err)
	}
	return out, nil
}

// DeleteRecents removes the given (mount_id, ref) rows in one
// transaction. Used by the "清理失效" cleanup: the app layer
// decides which rows are invalid (Stat says the file is gone)
// and hands them here.
func (db *DB) DeleteRecents(rows []Recent) (int, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	tx, err := db.SQL.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`DELETE FROM recents WHERE mount_id = ? AND ref = ?`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	n := 0
	for _, r := range rows {
		res, err := stmt.Exec(r.MountID, db.refToken(r.MountID, r.Ref))
		if err != nil {
			return 0, fmt.Errorf("cache: delete recent: %w", err)
		}
		if c, _ := res.RowsAffected(); c > 0 {
			n++
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("cache: delete recents: %w", err)
	}
	return n, nil
}
