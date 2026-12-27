// SPDX-License-Identifier: MPL-2.0
package cache

import (
	"database/sql"
	"fmt"
	"time"
)

// imagehost.go — the local 图床 link history (v0.72.24,
// migration v66). One row per (mount, ref): re-minting the same
// file refreshes the row (new URLs, revoked cleared, time
// bumped) instead of piling up duplicates. mount_name is a
// snapshot taken at mint time so the history still reads after
// the mount is renamed or removed. Desktop-only, never synced.

// ImageHostLink is one recorded 图床 direct link as stored.
type ImageHostLink struct {
	ID        string
	MountID   string
	MountName string
	Ref       string
	Name      string
	Size      int64
	DirectURL string
	ShareURL  string
	Revoked   bool
	CreatedAt time.Time
	// ExpireDays / ExpiresAt (v0.72.26): lifetime chosen at
	// upload; 0 / zero = never expires.
	ExpireDays int
	ExpiresAt  time.Time
}

// RecordImageHostLink upserts one minted link. The id is minted
// by the caller (app layer) and only used on first insert; a
// re-mint keeps the existing row's id so the UI row is stable.
func (db *DB) RecordImageHostLink(l ImageHostLink) error {
	if l.MountID == "" || l.Ref == "" || l.DirectURL == "" {
		return fmt.Errorf("cache: image host link needs a mount, a ref and a URL")
	}
	now := l.CreatedAt
	if now.IsZero() {
		now = time.Now()
	}
	expiresAt := ""
	if !l.ExpiresAt.IsZero() {
		expiresAt = l.ExpiresAt.UTC().Format(time.RFC3339)
	}
	// A re-mint without expiry info (right-click on an
	// expiring upload) keeps the recorded lifetime instead of
	// clearing it.
	_, err := db.SQL.Exec(`INSERT INTO image_host_links
		(id, mount_id, mount_name, ref, name, size, direct_url, share_url, revoked, created_at, expire_days, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?)
		ON CONFLICT(mount_id, ref) DO UPDATE SET
		mount_name=excluded.mount_name, name=excluded.name, size=excluded.size,
		direct_url=excluded.direct_url, share_url=excluded.share_url,
		revoked=0, created_at=excluded.created_at,
		expire_days=CASE WHEN excluded.expire_days > 0 THEN excluded.expire_days ELSE image_host_links.expire_days END,
		expires_at=CASE WHEN excluded.expire_days > 0 THEN excluded.expires_at ELSE image_host_links.expires_at END`,
		l.ID, l.MountID, l.MountName, l.Ref, l.Name, l.Size,
		l.DirectURL, l.ShareURL, now.UTC().Format(time.RFC3339),
		l.ExpireDays, expiresAt)
	if err != nil {
		return fmt.Errorf("cache: record image host link: %w", err)
	}
	return nil
}

const imageHostLinkColumns = `id, mount_id, mount_name, ref, name, size,
	direct_url, share_url, revoked, created_at, expire_days, expires_at`

// scanImageHostLinks drains a query over imageHostLinkColumns.
func scanImageHostLinks(rows *sql.Rows) ([]ImageHostLink, error) {
	defer rows.Close()
	var out []ImageHostLink
	for rows.Next() {
		var l ImageHostLink
		var revoked int
		var createdAt, expiresAt string
		if err := rows.Scan(&l.ID, &l.MountID, &l.MountName, &l.Ref, &l.Name, &l.Size,
			&l.DirectURL, &l.ShareURL, &revoked, &createdAt, &l.ExpireDays, &expiresAt); err != nil {
			return nil, fmt.Errorf("cache: list image host links: %w", err)
		}
		l.Revoked = revoked != 0
		if t, err := time.Parse(time.RFC3339, createdAt); err == nil {
			l.CreatedAt = t
		}
		if t, err := time.Parse(time.RFC3339, expiresAt); err == nil {
			l.ExpiresAt = t
		}
		out = append(out, l)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("cache: list image host links: %w", err)
	}
	return out, nil
}

// ListImageHostLinks returns every recorded link, newest first.
func (db *DB) ListImageHostLinks() ([]ImageHostLink, error) {
	rows, err := db.SQL.Query(`SELECT ` + imageHostLinkColumns + `
		FROM image_host_links ORDER BY created_at DESC, id DESC`)
	if err != nil {
		return nil, fmt.Errorf("cache: list image host links: %w", err)
	}
	return scanImageHostLinks(rows)
}

// ListRecentLiveImageHostLinks returns at most limit newest
// links that are still live at now — not revoked, with a URL,
// and not past their expiry — newest first. The filtering and
// the cap happen in SQL so callers that only show a handful
// (the menu bar's recent links) never load the whole history.
// expires_at is stored as UTC RFC3339 (” = never), so the
// string comparison against now in the same format is exact.
func (db *DB) ListRecentLiveImageHostLinks(limit int, now time.Time) ([]ImageHostLink, error) {
	if limit <= 0 {
		return nil, nil
	}
	rows, err := db.SQL.Query(`SELECT `+imageHostLinkColumns+`
		FROM image_host_links
		WHERE revoked = 0 AND direct_url <> ''
			AND (expires_at = '' OR expires_at > ?)
		ORDER BY created_at DESC, id DESC LIMIT ?`,
		now.UTC().Format(time.RFC3339), limit)
	if err != nil {
		return nil, fmt.Errorf("cache: list recent live image host links: %w", err)
	}
	return scanImageHostLinks(rows)
}

// GetImageHostLink returns one recorded link by id; ok is false
// when the row is gone (already deleted).
func (db *DB) GetImageHostLink(id string) (ImageHostLink, bool, error) {
	var l ImageHostLink
	var revoked int
	var createdAt, expiresAt string
	err := db.SQL.QueryRow(`SELECT id, mount_id, mount_name, ref, name, size,
		direct_url, share_url, revoked, created_at, expire_days, expires_at
		FROM image_host_links WHERE id = ?`, id).Scan(
		&l.ID, &l.MountID, &l.MountName, &l.Ref, &l.Name, &l.Size,
		&l.DirectURL, &l.ShareURL, &revoked, &createdAt, &l.ExpireDays, &expiresAt)
	if err == sql.ErrNoRows {
		return ImageHostLink{}, false, nil
	}
	if err != nil {
		return ImageHostLink{}, false, fmt.Errorf("cache: get image host link: %w", err)
	}
	l.Revoked = revoked != 0
	if t, err := time.Parse(time.RFC3339, createdAt); err == nil {
		l.CreatedAt = t
	}
	if t, err := time.Parse(time.RFC3339, expiresAt); err == nil {
		l.ExpiresAt = t
	}
	return l, true, nil
}

// DeleteImageHostLink removes one history row. The share itself
// is untouched — deleting the record never revokes the link.
// Removing a row that is not there is a no-op.
func (db *DB) DeleteImageHostLink(id string) error {
	if _, err := db.SQL.Exec(`DELETE FROM image_host_links WHERE id = ?`, id); err != nil {
		return fmt.Errorf("cache: delete image host link: %w", err)
	}
	return nil
}

// MarkImageHostLinkRevoked flags every row for (mount, ref) as
// revoked: a revoke deletes the file's share links wholesale,
// so all recorded links for that file die together. The rows
// stay as history, marked 已失效.
func (db *DB) MarkImageHostLinkRevoked(mountID, ref string) error {
	if _, err := db.SQL.Exec(`UPDATE image_host_links SET revoked = 1
		WHERE mount_id = ? AND ref = ?`, mountID, ref); err != nil {
		return fmt.Errorf("cache: mark image host link revoked: %w", err)
	}
	return nil
}
