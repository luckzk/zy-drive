// SPDX-License-Identifier: MPL-2.0
package cache

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// browse_state.go — the per-mount remembered browse directory
// (v0.43.0, migration v56). One row per mount: the crumb ref
// verbatim (a folder ID on Google Drive / OneDrive, a display
// path everywhere else) plus the display path the crumbs are
// rebuilt from. Desktop-only, never synced. The root needs no
// row — no row means "open at the root" — so SetBrowseState
// with the root ref deletes the row instead of storing it.
// Removal of a mount deletes its row (see DeleteMount).

// BrowseState is one mount's remembered browse directory as stored.
type BrowseState struct {
	MountID   string
	Ref       string
	Path      string
	UpdatedAt time.Time
}

// SetBrowseState remembers a mount's browse directory (upsert:
// re-navigation only refreshes the row, never duplicates it).
func (db *DB) SetBrowseState(mountID, ref, path string) error {
	if mountID == "" || ref == "" {
		return fmt.Errorf("cache: browse state needs a mount and a ref")
	}
	var err error
	if ref, err = db.sealField(mountID, ref); err != nil {
		return fmt.Errorf("cache: seal browse state: %w", err)
	}
	if path, err = db.sealField(mountID, path); err != nil {
		return fmt.Errorf("cache: seal browse state: %w", err)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	_, err = db.SQL.Exec(`INSERT INTO browse_state
		(mount_id, ref, path, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(mount_id) DO UPDATE SET
		ref=excluded.ref, path=excluded.path, updated_at=excluded.updated_at`,
		mountID, ref, path, now)
	if err != nil {
		return fmt.Errorf("cache: set browse state: %w", err)
	}
	return nil
}

// GetBrowseState returns a mount's remembered browse directory.
// found is false when there is no row (open at the root).
func (db *DB) GetBrowseState(mountID string) (BrowseState, bool, error) {
	var st BrowseState
	var updatedAt string
	err := db.SQL.QueryRow(`SELECT mount_id, ref, path, updated_at
		FROM browse_state WHERE mount_id = ?`, mountID).
		Scan(&st.MountID, &st.Ref, &st.Path, &updatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return BrowseState{}, false, nil
		}
		return BrowseState{}, false, fmt.Errorf("cache: get browse state: %w", err)
	}
	st.UpdatedAt, _ = time.Parse(time.RFC3339, updatedAt)
	if st.Ref, err = db.openField(mountID, st.Ref); err != nil {
		return BrowseState{}, false, err
	}
	if st.Path, err = db.openField(mountID, st.Path); err != nil {
		return BrowseState{}, false, err
	}
	return st, true, nil
}

// DeleteBrowseState forgets a mount's browse directory.
// Deleting a row that is not there is a no-op, not an error.
func (db *DB) DeleteBrowseState(mountID string) error {
	if _, err := db.SQL.Exec(`DELETE FROM browse_state WHERE mount_id = ?`, mountID); err != nil {
		return fmt.Errorf("cache: delete browse state: %w", err)
	}
	return nil
}
