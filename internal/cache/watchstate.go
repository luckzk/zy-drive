// SPDX-License-Identifier: MPL-2.0
package cache

import (
	"time"

	"github.com/luckzk/zy-drive/internal/logredact"
)

// SyncWatchState is one job's persisted 持续同步 watcher state
// (v0.72.57): the provider change cursor (Google Drive
// startPageToken / OneDrive deltaLink / Dropbox list_folder
// cursor) plus what the panel shows — last check time, pending
// (batched, not yet synced) change count, last watcher error.
// Persisted so an Agent/desktop restart resumes watching from
// the same cursor instead of replaying history or missing the
// changes that landed while it was down.
type SyncWatchState struct {
	JobID string
	// SrcMount is the source mount the cursor belongs to: a
	// cursor is only meaningful on the drive that issued it,
	// so a job whose source mount changed must not be fed the
	// old drive's cursor (or its pending count) after restart.
	SrcMount    string
	Cursor      string
	Pending     int
	LastCheckAt *time.Time
	LastError   string
	UpdatedAt   time.Time
}

// SaveSyncWatchState upserts one job's watcher state. The
// error text is redacted before it lands (provider errors
// embed delta/cursor token URLs); the cursor itself is the
// functional resume token and is stored as-is — it never
// leaves the DB except back to its provider.
func (db *DB) SaveSyncWatchState(s *SyncWatchState) error {
	var lastCheck *string
	if s.LastCheckAt != nil {
		v := s.LastCheckAt.UTC().Format(time.RFC3339)
		lastCheck = &v
	}
	_, err := db.SQL.Exec(`INSERT INTO sync_watch_state
		(job_id, src_mount, cursor, pending, last_check_at, last_error, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(job_id) DO UPDATE SET
			src_mount=excluded.src_mount, cursor=excluded.cursor,
			pending=excluded.pending,
			last_check_at=excluded.last_check_at,
			last_error=excluded.last_error, updated_at=excluded.updated_at`,
		s.JobID, s.SrcMount, s.Cursor, s.Pending, lastCheck, logredact.Redact(s.LastError),
		time.Now().UTC().Format(time.RFC3339))
	return err
}

// GetSyncWatchState loads one job's watcher state, if any.
func (db *DB) GetSyncWatchState(jobID string) (*SyncWatchState, bool, error) {
	var s SyncWatchState
	var lastCheck *string
	var updated string
	err := db.SQL.QueryRow(`SELECT job_id, src_mount, cursor, pending, last_check_at, last_error, updated_at
		FROM sync_watch_state WHERE job_id = ?`, jobID).
		Scan(&s.JobID, &s.SrcMount, &s.Cursor, &s.Pending, &lastCheck, &s.LastError, &updated)
	if err != nil {
		return nil, false, nil // no row (or unreadable): start fresh
	}
	if lastCheck != nil {
		t, _ := time.Parse(time.RFC3339, *lastCheck)
		s.LastCheckAt = &t
	}
	s.UpdatedAt, _ = time.Parse(time.RFC3339, updated)
	return &s, true, nil
}

// DeleteSyncWatchState drops one job's watcher state (job
// deleted or continuous sync turned off and cursor reset).
func (db *DB) DeleteSyncWatchState(jobID string) error {
	_, err := db.SQL.Exec(`DELETE FROM sync_watch_state WHERE job_id = ?`, jobID)
	return err
}
