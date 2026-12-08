// SPDX-License-Identifier: MPL-2.0
package player

import (
	"database/sql"
	"fmt"
	"time"
)

// progress.go — playback_progress storage (migration v58, see
// internal/cache/migrate.go). One row per (mount_id, ref):
// position/duration in milliseconds, size + mtime for the
// resume-validity check, dir_ref for rebuilding the playlist
// from "继续观看".

// playbackRow is one playback_progress row.
type playbackRow struct {
	MountID    string
	Ref        string
	PositionMs int64
	DurationMs int64
	Size       int64
	Mtime      time.Time
	DirRef     string
	UpdatedAt  time.Time
}

// playbackProgressDDL is the v58 table, repeated here so tests
// with a bare *sql.DB (no cache.Open migration run) can create
// it. It must stay identical to the v58 migration.
const playbackProgressDDL = `CREATE TABLE IF NOT EXISTS playback_progress (
	mount_id TEXT NOT NULL, ref TEXT NOT NULL,
	position_ms INTEGER NOT NULL DEFAULT 0, duration_ms INTEGER NOT NULL DEFAULT 0,
	size INTEGER NOT NULL DEFAULT -1, mtime TEXT NOT NULL DEFAULT '',
	dir_ref TEXT NOT NULL DEFAULT '', updated_at TEXT NOT NULL,
	PRIMARY KEY (mount_id, ref)
)`

// ensurePlaybackProgressTable creates the table when it does not
// exist yet (no-op on a migrated database).
func ensurePlaybackProgressTable(db *sql.DB) error {
	if db == nil {
		return fmt.Errorf("player: 数据库未初始化")
	}
	_, err := db.Exec(playbackProgressDDL)
	return err
}

// savePlaybackProgress upserts one row. Callers pass the file's
// current size/mtime so a later read can tell a replaced file
// from the one that was actually watched.
func savePlaybackProgress(db *sql.DB, codec *LocalRefCodec, mountID, ref string, positionMs, durationMs, size int64, mtime time.Time, dirRef string) error {
	if db == nil {
		return nil
	}
	if codec != nil && codec.Seal != nil {
		var err error
		if ref, dirRef, err = codec.Seal(mountID, ref, dirRef); err != nil {
			return err
		}
	}
	_, err := db.Exec(`INSERT INTO playback_progress
		(mount_id, ref, position_ms, duration_ms, size, mtime, dir_ref, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(mount_id, ref) DO UPDATE SET
		position_ms = excluded.position_ms, duration_ms = excluded.duration_ms,
		size = excluded.size, mtime = excluded.mtime, dir_ref = excluded.dir_ref,
		updated_at = excluded.updated_at`,
		mountID, ref, positionMs, durationMs, size,
		mtime.UTC().Format(time.RFC3339Nano), dirRef,
		time.Now().UTC().Format(time.RFC3339Nano))
	return err
}

// deletePlaybackProgress drops one row (watched-through, or a
// stale row whose file changed).
func deletePlaybackProgress(db *sql.DB, codec *LocalRefCodec, mountID, ref string) error {
	if db == nil {
		return nil
	}
	if codec != nil && codec.Token != nil {
		ref = codec.Token(mountID, ref)
	}
	_, err := db.Exec(`DELETE FROM playback_progress WHERE mount_id = ? AND ref = ?`, mountID, ref)
	return err
}

// loadPlaybackProgress reads one row. nil (no error) means the
// file was never watched.
func loadPlaybackProgress(db *sql.DB, codec *LocalRefCodec, mountID, ref string) (*playbackRow, error) {
	if db == nil {
		return nil, nil
	}
	storedRef := ref
	if codec != nil && codec.Token != nil {
		storedRef = codec.Token(mountID, ref)
	}
	row := db.QueryRow(`SELECT mount_id, ref, position_ms, duration_ms, size, mtime, dir_ref, updated_at
		FROM playback_progress WHERE mount_id = ? AND ref = ?`, mountID, storedRef)
	var r playbackRow
	var mtimeStr, updatedStr string
	if err := row.Scan(&r.MountID, &r.Ref, &r.PositionMs, &r.DurationMs, &r.Size, &mtimeStr, &r.DirRef, &updatedStr); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	if mtimeStr != "" {
		if t, err := time.Parse(time.RFC3339Nano, mtimeStr); err == nil {
			r.Mtime = t
		}
	}
	if updatedStr != "" {
		if t, err := time.Parse(time.RFC3339Nano, updatedStr); err == nil {
			r.UpdatedAt = t
		}
	}
	if codec != nil && codec.Open != nil {
		var err error
		if r.Ref, r.DirRef, err = codec.Open(r.MountID, r.Ref, r.DirRef); err != nil {
			return nil, err
		}
	}
	return &r, nil
}

// listPlaybackProgress reads all rows, newest first.
func listPlaybackProgress(db *sql.DB, codec *LocalRefCodec) ([]playbackRow, error) {
	if db == nil {
		return nil, nil
	}
	rows, err := db.Query(`SELECT mount_id, ref, position_ms, duration_ms, size, mtime, dir_ref, updated_at
		FROM playback_progress ORDER BY updated_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []playbackRow
	for rows.Next() {
		var r playbackRow
		var mtimeStr, updatedStr string
		if err := rows.Scan(&r.MountID, &r.Ref, &r.PositionMs, &r.DurationMs, &r.Size, &mtimeStr, &r.DirRef, &updatedStr); err != nil {
			return nil, err
		}
		if mtimeStr != "" {
			if t, err := time.Parse(time.RFC3339Nano, mtimeStr); err == nil {
				r.Mtime = t
			}
		}
		if updatedStr != "" {
			if t, err := time.Parse(time.RFC3339Nano, updatedStr); err == nil {
				r.UpdatedAt = t
			}
		}
		if codec != nil && codec.Open != nil {
			var err error
			if r.Ref, r.DirRef, err = codec.Open(r.MountID, r.Ref, r.DirRef); err != nil {
				return nil, err
			}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// resumable reports whether a row counts as "can resume": the
// position is past the opening and at least as far from the end
// (design §8). A row without a known duration is not resumable
// — there is no end to measure from. Video keeps the old
// 30-second margins.
func (r *playbackRow) resumable() bool {
	return r.resumableKind("video")
}

// resumableKind is resumable with the margin for kind: video
// uses 30 seconds at both ends; audio uses 10 (songs are
// short — a 30-second bar would miss most of a song's middle).
// Unknown kinds fall back to the video margin.
func (r *playbackRow) resumableKind(kind string) bool {
	if r == nil {
		return false
	}
	margin := 30.0
	if kind == "audio" {
		margin = 10
	}
	pos := float64(r.PositionMs) / 1000
	dur := float64(r.DurationMs) / 1000
	return dur > 0 && pos > margin && pos < dur-margin
}

// watchedThrough reports whether the row is at least 95% done —
// the file counts as watched and the row is dropped.
func (r *playbackRow) watchedThrough() bool {
	if r == nil || r.DurationMs <= 0 {
		return false
	}
	return float64(r.PositionMs) >= float64(r.DurationMs)*0.95
}
