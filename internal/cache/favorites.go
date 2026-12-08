// SPDX-License-Identifier: MPL-2.0
package cache

import (
	"fmt"
	"time"
)

// favorites.go — the local favorites table (v0.32.0, migration
// v54). Favorites are a desktop-only feature, never synced: one
// row per starred file, keyed by (mount_id, ref) so two accounts
// on the same provider never share a star. path / name are the
// display values at star time; the app layer re-Stats each row
// on list and reports whether the file is still there (see
// internal/app/favorites.go).

// Favorite is one starred file as stored.
type Favorite struct {
	MountID string
	Ref     string
	Path    string
	Name    string
	IsDir   bool
	AddedAt time.Time
}

// AddFavorite stars a file (upsert: re-starring only refreshes
// the display values, never duplicates the row).
// favoritePayload is the sealed form of a vault favorite row
// (v0.71.0): stored in the path column, name column holds the
// placeholder. The ref column holds the lookup token.
type favoritePayload struct {
	Ref  string `json:"ref"`
	Path string `json:"path"`
	Name string `json:"name"`
}

func (db *DB) AddFavorite(mountID, ref, path, name string, isDir bool) error {
	if mountID == "" || ref == "" {
		return fmt.Errorf("cache: favorite needs a mount and a ref")
	}
	if db.vaultMount(mountID) {
		sealed, err := db.sealPayload(mountID, favoritePayload{Ref: ref, Path: path, Name: name})
		if err != nil {
			return fmt.Errorf("cache: seal favorite: %w", err)
		}
		ref, path, name = db.refToken(mountID, ref), sealed, "保险库文件"
	}
	now := time.Now().UTC().Format(time.RFC3339)
	_, err := db.SQL.Exec(`INSERT INTO favorites
		(mount_id, ref, path, name, is_dir, added_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(mount_id, ref) DO UPDATE SET
		path=excluded.path, name=excluded.name, is_dir=excluded.is_dir`,
		mountID, ref, path, name, boolToInt(isDir), now)
	if err != nil {
		return fmt.Errorf("cache: add favorite: %w", err)
	}
	return nil
}

// RemoveFavorite unstars a file. Removing a row that is not
// there is a no-op, not an error. The match is on ref OR path:
// the stored ref is the stable server ID on ID-based mounts
// (Drive file ID, OneDrive item ID), while the UI only holds
// the display path once the file is gone and cannot be Stat'ed
// back to its ID — matching the path too lets an un-star still
// clear the row. A path never equals another row's ID, so the
// OR cannot remove the wrong star.
func (db *DB) RemoveFavorite(mountID, ref string) error {
	ref = db.refToken(mountID, ref)
	if _, err := db.SQL.Exec(`DELETE FROM favorites
		WHERE mount_id = ? AND (ref = ? OR path = ?)`,
		mountID, ref, ref); err != nil {
		return fmt.Errorf("cache: remove favorite: %w", err)
	}
	return nil
}

// IsFavorite reports whether a file is starred, matching on ref
// OR path for the same reason as RemoveFavorite.
func (db *DB) IsFavorite(mountID, ref string) (bool, error) {
	ref = db.refToken(mountID, ref)
	var n int
	if err := db.SQL.QueryRow(`SELECT COUNT(*) FROM favorites
		WHERE mount_id = ? AND (ref = ? OR path = ?)`,
		mountID, ref, ref).Scan(&n); err != nil {
		return false, fmt.Errorf("cache: is favorite: %w", err)
	}
	return n > 0, nil
}

// ListFavorites returns every starred file, newest first.
func (db *DB) ListFavorites() ([]Favorite, error) {
	rows, err := db.SQL.Query(`SELECT mount_id, ref, path, name, is_dir, added_at
		FROM favorites ORDER BY added_at DESC, mount_id, ref`)
	if err != nil {
		return nil, fmt.Errorf("cache: list favorites: %w", err)
	}
	defer rows.Close()
	var out []Favorite
	for rows.Next() {
		var f Favorite
		var isDir int
		var addedAt string
		if err := rows.Scan(&f.MountID, &f.Ref, &f.Path, &f.Name, &isDir, &addedAt); err != nil {
			return nil, fmt.Errorf("cache: list favorites: %w", err)
		}
		if db.vaultMount(f.MountID) {
			var payload favoritePayload
			if ok, err := db.openPayload(f.MountID, f.Path, &payload); err != nil {
				return nil, err
			} else if ok {
				f.Ref, f.Path, f.Name = payload.Ref, payload.Path, payload.Name
			}
		}
		f.IsDir = isDir != 0
		if t, err := time.Parse(time.RFC3339, addedAt); err == nil {
			f.AddedAt = t
		}
		out = append(out, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("cache: list favorites: %w", err)
	}
	return out, nil
}

// DeleteFavorites removes the given (mount_id, ref) rows in one
// statement. Used by the "清理失效收藏" cleanup: the app layer
// decides which rows are invalid (Stat says the file is gone)
// and hands them here.
func (db *DB) DeleteFavorites(rows []Favorite) (int, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	tx, err := db.SQL.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.Prepare(`DELETE FROM favorites WHERE mount_id = ? AND ref = ?`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	n := 0
	for _, f := range rows {
		res, err := stmt.Exec(f.MountID, db.refToken(f.MountID, f.Ref))
		if err != nil {
			return 0, fmt.Errorf("cache: delete favorite: %w", err)
		}
		if c, _ := res.RowsAffected(); c > 0 {
			n++
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("cache: delete favorites: %w", err)
	}
	return n, nil
}
