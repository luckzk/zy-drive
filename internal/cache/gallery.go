// SPDX-License-Identifier: MPL-2.0
package cache

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// gallery.go — the gallery page's local store (migration v83):
// sources the user picked on the gallery page (a whole mount or
// one folder, recursive), the media index a scan builds from
// them, and per-folder listing fingerprints for incremental
// rescans. Everything here is local-only bookkeeping: removing
// a source deletes index rows, never cloud files. Vaults are
// never gallery sources, so no sealed-payload handling exists
// in this file on purpose.

// GallerySource is one picked gallery source as stored.
type GallerySource struct {
	ID        string
	MountID   string
	Ref       string // driver ref of the folder; "" = mount root (whole drive)
	Path      string // display path, "/" for the whole drive
	Enabled   bool
	ItemCount int
	// ImageCount/VideoCount split ItemCount by kind (filled by
	// ListGallerySources; the gallery's 展示视频 switch counts
	// the stream with the same split so header/chips/source
	// cards never disagree).
	ImageCount int
	VideoCount int
	LastScanAt time.Time // zero = never scanned
	CreatedAt  time.Time
	// DeltaCursor is the provider change-feed cursor bound to
	// the index (v84): captured before the full scan that
	// built/refreshed the index, advanced only by a delta
	// scan that applied cleanly. "" = no cursor (drive has
	// no change feed, or no full scan since v84 yet).
	DeltaCursor string
	// LastFullScanAt stamps the last fingerprint full scan;
	// the app layer forces a calibration full scan when it
	// is older than a week so feed misses cannot accumulate.
	LastFullScanAt time.Time
	// LastScanMode is "full" | "delta" | "" (never scanned),
	// for the source card's scan label.
	LastScanMode string
	// CaseInsensitivePaths is a transient add-time hint (never
	// stored): Dropbox/OneDrive paths compare case-insensitively
	// for the overlap guard, so "/Photos" and "/photos" on those
	// drives are the same folder and must not both be sources.
	CaseInsensitivePaths bool
}

// ErrGallerySourceOverlap: the candidate source overlaps an
// existing source on the same drive (whole drive vs a folder,
// or parent vs child folder). Overlapping sources index the
// same photos twice — stream duplicates and doubled counts —
// so the store refuses them; the app layer words it with the
// drive name and both paths.
var ErrGallerySourceOverlap = errors.New("cache: gallery source overlaps an existing source")

// ErrGallerySourceGone: a scan tried to write back for a
// source that was removed (or whose drive was deleted) while
// it ran. The write is refused whole: no orphan index rows,
// no resurrected source.
var ErrGallerySourceGone = errors.New("cache: gallery source no longer exists")

// normalizeGalleryPath canonicalises a source display path:
// leading slash, no trailing slash, root stays "/".
func normalizeGalleryPath(p string) string {
	parts := []string{}
	for _, seg := range strings.Split(p, "/") {
		if seg != "" && seg != "." {
			parts = append(parts, seg)
		}
	}
	if len(parts) == 0 {
		return "/"
	}
	return "/" + strings.Join(parts, "/")
}

// galleryPathsOverlap reports whether two source paths on one
// drive overlap: equal, whole-drive vs anything, or one
// containing the other ("/照片" vs "/照片/2026", but not
// "/照片备份").
func galleryPathsOverlap(a, b string, caseInsensitive bool) bool {
	x, y := normalizeGalleryPath(a), normalizeGalleryPath(b)
	if caseInsensitive {
		x, y = strings.ToLower(x), strings.ToLower(y)
	}
	if x == y || x == "/" || y == "/" {
		return true
	}
	return strings.HasPrefix(x, y+"/") || strings.HasPrefix(y, x+"/")
}

// GalleryItem is one indexed photo/video.
type GalleryItem struct {
	SourceID    string
	MountID     string
	Ref         string
	Path        string
	Name        string
	Kind        string // "image" | "video"
	Size        int64
	ModTime     time.Time
	Width       int
	Height      int
	DurationSec float64
	// StableID is the rename-proof provider identity (v84),
	// for matching change-feed entries to indexed items.
	// Empty on drives without item IDs and on pre-v84 rows
	// until their next full scan.
	StableID string
	// ThumbURL is the provider-issued thumbnail URL captured at
	// scan time when the listing carried one (Drive/Drime/189).
	// Short-lived by nature: the app layer re-asks the provider
	// when it stops working, never trusts it long-term.
	ThumbURL string
}

func scanGallerySource(row interface{ Scan(...any) error }) (GallerySource, error) {
	var s GallerySource
	var enabled int
	var lastScan, created, lastFull string
	err := row.Scan(&s.ID, &s.MountID, &s.Ref, &s.Path, &enabled,
		&s.ItemCount, &lastScan, &created,
		&s.DeltaCursor, &lastFull, &s.LastScanMode)
	if err != nil {
		return s, err
	}
	s.Enabled = enabled != 0
	if lastScan != "" {
		s.LastScanAt, _ = time.Parse(time.RFC3339, lastScan)
	}
	if lastFull != "" {
		s.LastFullScanAt, _ = time.Parse(time.RFC3339, lastFull)
	}
	s.CreatedAt, _ = time.Parse(time.RFC3339, created)
	return s, nil
}

const gallerySourceCols = `id, mount_id, ref, path, enabled, item_count, last_scan_at, created_at, delta_cursor, last_full_scan_at, last_scan_mode`

// GalleryOverlapError names both sides of a refused add so
// the app layer can word it with the drive and folder names.
// It unwraps to ErrGallerySourceOverlap.
type GalleryOverlapError struct {
	Candidate GallerySource
	Existing  GallerySource
}

func (e *GalleryOverlapError) Error() string {
	return fmt.Sprintf("%s: %s", ErrGallerySourceOverlap, e.Existing.Path)
}

func (e *GalleryOverlapError) Unwrap() error { return ErrGallerySourceOverlap }

// AddGallerySources inserts a whole batch in ONE transaction:
// any refusal (overlap, store error) rolls back every source
// in the batch, so a failed add never leaves half the picks
// stored (and scanning) behind an error message. Adding the
// same (mount, ref) twice returns the existing row with
// added=false instead of duplicating it. A source that
// overlaps an existing one on the same drive (whole drive vs
// folder, parent vs child) is refused with
// *GalleryOverlapError — checked inside the insert
// transaction, against stored rows and earlier batch picks
// alike. Callers serialise concurrent batches with
// RunSerialized: a deferred transaction that reads then
// writes can otherwise fail SQLITE_BUSY_SNAPSHOT, which
// busy_timeout does not retry.
func (db *DB) AddGallerySources(batch []GallerySource) ([]GallerySource, []bool, error) {
	now := time.Now().UTC()
	for i := range batch {
		if batch[i].ID == "" || batch[i].MountID == "" {
			return nil, nil, fmt.Errorf("cache: gallery source needs an id and a mount")
		}
		batch[i].Path = normalizeGalleryPath(batch[i].Path)
		if batch[i].CreatedAt.IsZero() {
			batch[i].CreatedAt = now
		}
	}
	tx, err := db.SQL.Begin()
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	byMount := map[string][]GallerySource{}
	loadMount := func(mountID string) error {
		if _, ok := byMount[mountID]; ok {
			return nil
		}
		rows, err := tx.Query(`SELECT `+gallerySourceCols+`
			FROM gallery_sources WHERE mount_id = ?`, mountID)
		if err != nil {
			return fmt.Errorf("cache: add gallery source: %w", err)
		}
		defer rows.Close()
		var existing []GallerySource
		for rows.Next() {
			row, err := scanGallerySource(rows)
			if err != nil {
				return fmt.Errorf("cache: add gallery source: %w", err)
			}
			existing = append(existing, row)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("cache: add gallery source: %w", err)
		}
		byMount[mountID] = existing
		return nil
	}
	out := make([]GallerySource, 0, len(batch))
	added := make([]bool, 0, len(batch))
	for _, s := range batch {
		if err := loadMount(s.MountID); err != nil {
			return nil, nil, err
		}
		existing := byMount[s.MountID]
		dup := -1
		for i, row := range existing {
			// Same folder identity (ID-based drives keep the
			// ref across a rename, so the stored path may
			// differ), or the whole drive re-added:
			// idempotent, not overlap.
			if row.Ref == s.Ref && (s.Ref != "" || s.Path == "/") {
				dup = i
				break
			}
		}
		if dup >= 0 {
			out = append(out, existing[dup])
			added = append(added, false)
			continue
		}
		for _, row := range existing {
			if galleryPathsOverlap(s.Path, row.Path, s.CaseInsensitivePaths) {
				return nil, nil, &GalleryOverlapError{Candidate: s, Existing: row}
			}
		}
		if _, err := tx.Exec(`INSERT INTO gallery_sources
			(id, mount_id, ref, path, enabled, item_count, last_scan_at, created_at)
			VALUES (?, ?, ?, ?, ?, 0, '', ?)`,
			s.ID, s.MountID, s.Ref, s.Path, boolToInt(s.Enabled),
			s.CreatedAt.UTC().Format(time.RFC3339)); err != nil {
			return nil, nil, fmt.Errorf("cache: add gallery source: %w", err)
		}
		byMount[s.MountID] = append(existing, s)
		out = append(out, s)
		added = append(added, true)
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, fmt.Errorf("cache: add gallery source: %w", err)
	}
	return out, added, nil
}

// AddGallerySource inserts one source (AddGallerySources of
// one). On overlap the returned row is the conflicting
// existing source.
func (db *DB) AddGallerySource(s GallerySource) (GallerySource, bool, error) {
	rows, added, err := db.AddGallerySources([]GallerySource{s})
	if err != nil {
		var oe *GalleryOverlapError
		if errors.As(err, &oe) {
			return oe.Existing, false, err
		}
		return s, false, err
	}
	return rows[0], added[0], nil
}

// GallerySourceByMountRef returns the source for one mount+ref.
func (db *DB) GallerySourceByMountRef(mountID, ref string) (GallerySource, error) {
	row := db.SQL.QueryRow(`SELECT `+gallerySourceCols+`
		FROM gallery_sources WHERE mount_id = ? AND ref = ?`, mountID, ref)
	s, err := scanGallerySource(row)
	if err != nil {
		return s, fmt.Errorf("cache: gallery source lookup: %w", err)
	}
	return s, nil
}

// GallerySourceByID returns one source by id.
func (db *DB) GallerySourceByID(id string) (GallerySource, error) {
	row := db.SQL.QueryRow(`SELECT `+gallerySourceCols+`
		FROM gallery_sources WHERE id = ?`, id)
	s, err := scanGallerySource(row)
	if err != nil {
		return s, fmt.Errorf("cache: gallery source lookup: %w", err)
	}
	return s, nil
}

// ListGallerySources returns every source, oldest first (the
// order the user added them — the source cards keep it).
func (db *DB) ListGallerySources() ([]GallerySource, error) {
	rows, err := db.SQL.Query(`SELECT ` + gallerySourceCols + `
		FROM gallery_sources ORDER BY created_at, id`)
	if err != nil {
		return nil, fmt.Errorf("cache: list gallery sources: %w", err)
	}
	defer rows.Close()
	var out []GallerySource
	for rows.Next() {
		s, err := scanGallerySource(rows)
		if err != nil {
			return nil, fmt.Errorf("cache: list gallery sources: %w", err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Split counts by kind in one grouped query.
	krows, err := db.SQL.Query(`SELECT source_id, kind, COUNT(*)
		FROM gallery_items GROUP BY source_id, kind`)
	if err != nil {
		return nil, fmt.Errorf("cache: gallery kind counts: %w", err)
	}
	defer krows.Close()
	byID := map[string]*GallerySource{}
	for i := range out {
		byID[out[i].ID] = &out[i]
	}
	for krows.Next() {
		var id, kind string
		var n int
		if err := krows.Scan(&id, &kind, &n); err != nil {
			return nil, fmt.Errorf("cache: gallery kind counts: %w", err)
		}
		if s, ok := byID[id]; ok {
			if kind == "video" {
				s.VideoCount = n
			} else {
				s.ImageCount = n
			}
		}
	}
	return out, krows.Err()
}

// SetGallerySourceEnabled flips the show/hide switch. Hiding a
// source keeps its index; it only leaves the gallery stream.
func (db *DB) SetGallerySourceEnabled(id string, enabled bool) error {
	_, err := db.SQL.Exec(`UPDATE gallery_sources SET enabled = ? WHERE id = ?`,
		boolToInt(enabled), id)
	if err != nil {
		return fmt.Errorf("cache: gallery source enabled: %w", err)
	}
	return nil
}

// RemoveGallerySource deletes the source and its index rows.
// Cloud files are never touched.
func (db *DB) RemoveGallerySource(id string) error {
	tx, err := db.SQL.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{
		`DELETE FROM gallery_items WHERE source_id = ?`,
		`DELETE FROM gallery_dirs WHERE source_id = ?`,
		`DELETE FROM gallery_sources WHERE id = ?`,
	} {
		if _, err := tx.Exec(q, id); err != nil {
			return fmt.Errorf("cache: remove gallery source: %w", err)
		}
	}
	return tx.Commit()
}

// GalleryDir is one indexed folder of a source: its driver
// ref, display path ("/照片/" form, v84 — a folder rename
// from the change feed rewrites item paths by this prefix),
// and the listing fingerprint from the last full scan that
// visited it ("" = touched by a delta scan since, so the
// next full scan rewrites the folder instead of trusting it).
type GalleryDir struct {
	Ref         string
	Path        string
	Fingerprint string
}

// GalleryDirs returns the indexed folders of one source,
// keyed by folder ref.
func (db *DB) GalleryDirs(sourceID string) (map[string]GalleryDir, error) {
	rows, err := db.SQL.Query(`SELECT dir_ref, path, fingerprint
		FROM gallery_dirs WHERE source_id = ?`, sourceID)
	if err != nil {
		return nil, fmt.Errorf("cache: gallery dirs: %w", err)
	}
	defer rows.Close()
	out := map[string]GalleryDir{}
	for rows.Next() {
		var d GalleryDir
		if err := rows.Scan(&d.Ref, &d.Path, &d.Fingerprint); err != nil {
			return nil, fmt.Errorf("cache: gallery dirs: %w", err)
		}
		out[d.Ref] = d
	}
	return out, rows.Err()
}

// gallerySourceExistsTx is the removed-while-scanning guard
// shared by both scan write-backs.
func gallerySourceExistsTx(tx *sql.Tx, sourceID string) error {
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM gallery_sources WHERE id = ?`,
		sourceID).Scan(&n); err != nil {
		return fmt.Errorf("cache: gallery source exists: %w", err)
	}
	if n == 0 {
		return ErrGallerySourceGone
	}
	return nil
}

// GalleryScanResult is what one scan writes back: the full item
// set for folders whose listing changed, the refs of folders
// that vanished (their items are dropped), and the new
// fingerprint of every folder the scan visited.
type GalleryScanResult struct {
	// ChangedDirs maps folder ref -> its media items (direct
	// children only). Unchanged folders are absent: their
	// indexed items stay as they are.
	ChangedDirs map[string][]GalleryItem
	// ChangedDirPaths are the display paths ("/照片/" form) of
	// the changed folders: their direct-child items are pruned
	// before the fresh ones land, so a file deleted from a
	// changed folder leaves the index.
	ChangedDirPaths []string
	// RemovedDirs are folder refs indexed before but not seen
	// in this scan; items under them are deleted. Item rows
	// carry no dir column, so removal matches by path prefix
	// via RemovedDirPaths (display paths, "/"-terminated).
	RemovedDirPaths []string
	// Fingerprints is every visited folder's new fingerprint.
	Fingerprints map[string]string
	// DirPaths is every visited folder's display path
	// ("/照片/" form), stored beside its fingerprint.
	DirPaths map[string]string
	// DeltaCursor, when non-empty, is the change-feed cursor
	// captured before this full scan; it is bound to the
	// index in the same transaction. Empty keeps any stored
	// cursor (replaying from it later is idempotent).
	DeltaCursor string
	// NewSourcePath, when non-empty, is the source root's
	// current display path (the root folder was renamed
	// since the source was added): the stored path is
	// rewritten in the same transaction, so overlap checks
	// and the source card stop using the pre-rename path.
	NewSourcePath string
	// TotalItems is the source's item count after the scan.
	TotalItems int
}

// ApplyGalleryScan writes one scan result in a single
// transaction and stamps the source's last-scan time + count.
func (db *DB) ApplyGalleryScan(sourceID string, res GalleryScanResult) error {
	tx, err := db.SQL.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Removed while scanning: refuse the whole write so no
	// orphan index rows outlive the source. The stamp update
	// at the end re-checks (rows affected) for a removal that
	// lands mid-transaction.
	if err := gallerySourceExistsTx(tx, sourceID); err != nil {
		return err
	}
	// Prune direct children of changed folders first (a deleted
	// file's ref is simply absent from the new listing), then
	// upsert the fresh items. Subfolders carry their own
	// fingerprint and are pruned only when they change/vanish.
	for _, p := range res.ChangedDirPaths {
		if p == "" {
			continue
		}
		// Prune the canonical "/照片/" form and the legacy
		// no-leading-slash form older scans stored for
		// path-based drives without one （天翼 root files were
		// indexed as "a.jpg"): without the second delete a
		// deleted legacy row would linger forever, since the
		// fresh upsert only rewrites rows that still exist.
		for _, prefix := range []string{p, strings.TrimPrefix(p, "/")} {
			if _, err := tx.Exec(`DELETE FROM gallery_items
				WHERE source_id = ? AND path LIKE ? ESCAPE '\'
				  AND instr(substr(path, ?), '/') = 0`,
				sourceID, escapeLike(prefix)+"%", len([]rune(prefix))+1); err != nil {
				return fmt.Errorf("cache: gallery scan prune changed: %w", err)
			}
		}
	}
	for _, items := range res.ChangedDirs {
		for _, it := range items {
			if _, err := tx.Exec(`INSERT INTO gallery_items
				(source_id, mount_id, ref, path, name, kind, size,
				 mod_time, width, height, duration_sec, thumb_url, stable_id)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
				ON CONFLICT(source_id, ref) DO UPDATE SET
				 mount_id=excluded.mount_id, path=excluded.path,
				 name=excluded.name, kind=excluded.kind,
				 size=excluded.size, mod_time=excluded.mod_time,
				 stable_id=CASE WHEN excluded.stable_id <> '' THEN excluded.stable_id ELSE gallery_items.stable_id END,
				 width=CASE WHEN excluded.width > 0 THEN excluded.width ELSE gallery_items.width END,
				 height=CASE WHEN excluded.height > 0 THEN excluded.height ELSE gallery_items.height END,
				 duration_sec=CASE WHEN excluded.duration_sec > 0 THEN excluded.duration_sec ELSE gallery_items.duration_sec END,
				 thumb_url=excluded.thumb_url`,
				it.SourceID, it.MountID, it.Ref, it.Path, it.Name,
				it.Kind, it.Size, it.ModTime.UTC().Format(time.RFC3339),
				it.Width, it.Height, it.DurationSec, it.ThumbURL, it.StableID); err != nil {
				return fmt.Errorf("cache: gallery scan upsert: %w", err)
			}
		}
	}
	for _, prefix := range res.RemovedDirPaths {
		// An empty prefix would LIKE-match every row of the
		// source (the 天翼 root-file bug: parent of "a.jpg"
		// computed as "" and the second scan wiped the whole
		// index). Never let a malformed prefix delete.
		if prefix == "" {
			continue
		}
		for _, p := range []string{prefix, strings.TrimPrefix(prefix, "/")} {
			if p == "" {
				continue
			}
			if _, err := tx.Exec(`DELETE FROM gallery_items
				WHERE source_id = ? AND path LIKE ? ESCAPE '\'`,
				sourceID, escapeLike(p)+"%"); err != nil {
				return fmt.Errorf("cache: gallery scan prune: %w", err)
			}
		}
	}
	// Fingerprints: replace the whole set for the source so
	// vanished folders do not linger.
	if _, err := tx.Exec(`DELETE FROM gallery_dirs WHERE source_id = ?`, sourceID); err != nil {
		return fmt.Errorf("cache: gallery scan dirs: %w", err)
	}
	for dirRef, fp := range res.Fingerprints {
		if _, err := tx.Exec(`INSERT INTO gallery_dirs
			(source_id, dir_ref, fingerprint, path) VALUES (?, ?, ?, ?)`,
			sourceID, dirRef, fp, res.DirPaths[dirRef]); err != nil {
			return fmt.Errorf("cache: gallery scan dirs: %w", err)
		}
	}
	total := res.TotalItems
	if total < 0 {
		if err := tx.QueryRow(`SELECT COUNT(*) FROM gallery_items
			WHERE source_id = ?`, sourceID).Scan(&total); err != nil {
			return fmt.Errorf("cache: gallery scan count: %w", err)
		}
	}
	now := time.Now().UTC().Format(time.RFC3339)
	stamp, err := tx.Exec(`UPDATE gallery_sources
		SET item_count = ?, last_scan_at = ?, last_full_scan_at = ?,
			last_scan_mode = 'full',
			delta_cursor = CASE WHEN ? <> '' THEN ? ELSE delta_cursor END,
			path = CASE WHEN ? <> '' THEN ? ELSE path END
		WHERE id = ?`,
		total, now, now, res.DeltaCursor, res.DeltaCursor,
		res.NewSourcePath, res.NewSourcePath, sourceID)
	if err != nil {
		return fmt.Errorf("cache: gallery scan stamp: %w", err)
	}
	if n, _ := stamp.RowsAffected(); n == 0 {
		return ErrGallerySourceGone // removed mid-scan: roll back
	}
	return tx.Commit()
}

// DeleteGallerySourcesByMount removes every source (and its
// index) belonging to a mount being deleted, in the caller's
// transaction when tx is non-nil. Deleting a drive must take
// its gallery rows with it: left behind, the stream kept
// showing the dead drive's photos and opening one resolved
// the same path on a different drive.
func deleteGallerySourcesByMountTx(tx *sql.Tx, mountID string) error {
	for _, q := range []string{
		`DELETE FROM gallery_items WHERE mount_id = ?`,
		`DELETE FROM gallery_dirs WHERE source_id IN
			(SELECT id FROM gallery_sources WHERE mount_id = ?)`,
		`DELETE FROM gallery_sources WHERE mount_id = ?`,
	} {
		if _, err := tx.Exec(q, mountID); err != nil {
			return fmt.Errorf("cache: delete gallery sources by mount: %w", err)
		}
	}
	return nil
}

// ListGalleryItems returns one page of the gallery stream:
// enabled sources only, newest first. sourceID "" = all
// enabled sources. The second return is the total count for
// the same filter (for the header count + pagination).
// Items whose mount row is gone never enter the stream (a
// drive deleted before the by-mount cleanup existed): the
// JOIN on mounts is the guard, so totals stay exact.
func (db *DB) ListGalleryItems(sourceID string, limit, offset int, includeVideos bool) ([]GalleryItem, int, error) {
	where := `s.enabled = 1`
	args := []any{}
	if !includeVideos {
		where += ` AND i.kind != 'video'`
	}
	if sourceID != "" {
		where += ` AND i.source_id = ?`
		args = append(args, sourceID)
	}
	var total int
	if err := db.SQL.QueryRow(`SELECT COUNT(*) FROM gallery_items i
		JOIN gallery_sources s ON s.id = i.source_id
		JOIN mounts m ON m.id = i.mount_id WHERE `+where, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("cache: gallery items count: %w", err)
	}
	if limit <= 0 {
		limit = 200
	}
	rows, err := db.SQL.Query(`SELECT i.source_id, i.mount_id, i.ref, i.path,
		i.name, i.kind, i.size, i.mod_time, i.width, i.height,
		i.duration_sec, i.thumb_url, i.stable_id
		FROM gallery_items i JOIN gallery_sources s ON s.id = i.source_id
		JOIN mounts m ON m.id = i.mount_id
		WHERE `+where+` ORDER BY i.mod_time DESC, i.ref LIMIT ? OFFSET ?`,
		append(args, limit, offset)...)
	if err != nil {
		return nil, 0, fmt.Errorf("cache: gallery items: %w", err)
	}
	defer rows.Close()
	var out []GalleryItem
	for rows.Next() {
		var it GalleryItem
		var mod string
		if err := rows.Scan(&it.SourceID, &it.MountID, &it.Ref, &it.Path,
			&it.Name, &it.Kind, &it.Size, &mod, &it.Width, &it.Height,
			&it.DurationSec, &it.ThumbURL, &it.StableID); err != nil {
			return nil, 0, fmt.Errorf("cache: gallery items: %w", err)
		}
		it.ModTime, _ = time.Parse(time.RFC3339, mod)
		out = append(out, it)
	}
	return out, total, rows.Err()
}

// GalleryItemCount returns the indexed count for one source
// (scan bookkeeping; the source row also carries it).
func (db *DB) GalleryItemCount(sourceID string) (int, error) {
	var n int
	err := db.SQL.QueryRow(`SELECT COUNT(*) FROM gallery_items WHERE source_id = ?`,
		sourceID).Scan(&n)
	if err != nil && err != sql.ErrNoRows {
		return 0, fmt.Errorf("cache: gallery item count: %w", err)
	}
	return n, nil
}

// UpdateGalleryItemDims records pixel dimensions learned while
// generating a thumbnail, so the masonry layout stops guessing
// the aspect ratio. Missing rows are a no-op.
func (db *DB) UpdateGalleryItemDims(sourceID, ref string, width, height int) error {
	if width <= 0 || height <= 0 {
		return nil
	}
	_, err := db.SQL.Exec(`UPDATE gallery_items SET width = ?, height = ?
		WHERE source_id = ? AND ref = ?`, width, height, sourceID, ref)
	if err != nil {
		return fmt.Errorf("cache: gallery item dims: %w", err)
	}
	return nil
}

// ListGalleryItemsBySource returns every indexed item of one
// source regardless of its enabled switch (scan pruning reads
// it; the gallery stream uses ListGalleryItems instead).
func (db *DB) ListGalleryItemsBySource(sourceID string) ([]GalleryItem, error) {
	rows, err := db.SQL.Query(`SELECT source_id, mount_id, ref, path,
		name, kind, size, mod_time, width, height, duration_sec, thumb_url, stable_id
		FROM gallery_items WHERE source_id = ?`, sourceID)
	if err != nil {
		return nil, fmt.Errorf("cache: gallery items by source: %w", err)
	}
	defer rows.Close()
	var out []GalleryItem
	for rows.Next() {
		var it GalleryItem
		var mod string
		if err := rows.Scan(&it.SourceID, &it.MountID, &it.Ref, &it.Path,
			&it.Name, &it.Kind, &it.Size, &mod, &it.Width, &it.Height,
			&it.DurationSec, &it.ThumbURL, &it.StableID); err != nil {
			return nil, fmt.Errorf("cache: gallery items by source: %w", err)
		}
		it.ModTime, _ = time.Parse(time.RFC3339, mod)
		out = append(out, it)
	}
	return out, rows.Err()
}

// GalleryDeltaResult is the final-state diff one change-feed
// scan writes back: items to upsert/delete and folders to
// upsert/delete, computed by the app layer replaying the feed
// onto the indexed model. NewCursor advances only inside
// this transaction, so a failed apply replays the same
// changes next time instead of consuming them.
type GalleryDeltaResult struct {
	UpsertItems   []GalleryItem
	DeleteRefs    []string
	UpsertDirs    []GalleryDir
	DeleteDirRefs []string
	NewCursor     string
	// NewSourcePath, when non-empty, is the source root's new
	// display path (the root folder itself was renamed).
	NewSourcePath string
}

// ApplyGalleryDelta writes one delta scan result in a single
// transaction and stamps the source's last-scan time, mode
// and advanced cursor. last_full_scan_at is untouched: the
// weekly calibration clock keeps running from the last full
// scan.
func (db *DB) ApplyGalleryDelta(sourceID string, res GalleryDeltaResult) error {
	tx, err := db.SQL.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := gallerySourceExistsTx(tx, sourceID); err != nil {
		return err
	}
	for _, ref := range res.DeleteRefs {
		if _, err := tx.Exec(`DELETE FROM gallery_items
			WHERE source_id = ? AND ref = ?`, sourceID, ref); err != nil {
			return fmt.Errorf("cache: gallery delta delete: %w", err)
		}
	}
	for _, it := range res.UpsertItems {
		if _, err := tx.Exec(`INSERT INTO gallery_items
			(source_id, mount_id, ref, path, name, kind, size,
			 mod_time, width, height, duration_sec, thumb_url, stable_id)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(source_id, ref) DO UPDATE SET
			 mount_id=excluded.mount_id, path=excluded.path,
			 name=excluded.name, kind=excluded.kind,
			 size=excluded.size, mod_time=excluded.mod_time,
			 width=CASE WHEN excluded.width > 0 THEN excluded.width ELSE gallery_items.width END,
			 height=CASE WHEN excluded.height > 0 THEN excluded.height ELSE gallery_items.height END,
			 duration_sec=CASE WHEN excluded.duration_sec > 0 THEN excluded.duration_sec ELSE gallery_items.duration_sec END,
			 thumb_url=excluded.thumb_url,
			 stable_id=CASE WHEN excluded.stable_id <> '' THEN excluded.stable_id ELSE gallery_items.stable_id END`,
			it.SourceID, it.MountID, it.Ref, it.Path, it.Name,
			it.Kind, it.Size, it.ModTime.UTC().Format(time.RFC3339),
			it.Width, it.Height, it.DurationSec, it.ThumbURL, it.StableID); err != nil {
			return fmt.Errorf("cache: gallery delta upsert: %w", err)
		}
	}
	for _, ref := range res.DeleteDirRefs {
		if _, err := tx.Exec(`DELETE FROM gallery_dirs
			WHERE source_id = ? AND dir_ref = ?`, sourceID, ref); err != nil {
			return fmt.Errorf("cache: gallery delta dir delete: %w", err)
		}
	}
	for _, d := range res.UpsertDirs {
		if _, err := tx.Exec(`INSERT INTO gallery_dirs
			(source_id, dir_ref, fingerprint, path) VALUES (?, ?, ?, ?)
			ON CONFLICT(source_id, dir_ref) DO UPDATE SET
			 fingerprint=excluded.fingerprint, path=excluded.path`,
			sourceID, d.Ref, d.Fingerprint, d.Path); err != nil {
			return fmt.Errorf("cache: gallery delta dir upsert: %w", err)
		}
	}
	var total int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM gallery_items
		WHERE source_id = ?`, sourceID).Scan(&total); err != nil {
		return fmt.Errorf("cache: gallery delta count: %w", err)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	stamp, err := tx.Exec(`UPDATE gallery_sources
		SET item_count = ?, last_scan_at = ?, last_scan_mode = 'delta',
			delta_cursor = CASE WHEN ? <> '' THEN ? ELSE delta_cursor END,
			path = CASE WHEN ? <> '' THEN ? ELSE path END
		WHERE id = ?`,
		total, now, res.NewCursor, res.NewCursor,
		res.NewSourcePath, res.NewSourcePath, sourceID)
	if err != nil {
		return fmt.Errorf("cache: gallery delta stamp: %w", err)
	}
	if n, _ := stamp.RowsAffected(); n == 0 {
		return ErrGallerySourceGone // removed mid-scan: roll back
	}
	return tx.Commit()
}
