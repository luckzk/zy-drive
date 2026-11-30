// SPDX-License-Identifier: MPL-2.0
package cache

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/luckzk/zy-drive/internal/domain"
)

// manifests.go — v0.24.0 per-task bundles (agent-per-task-bundle
// design §3.1): package_manifests tracks one archived bundle file
// per task, pending_cleanups tracks bundle files whose deletion was
// promised by a job delete but failed at the time. Both are derived
// data: the sync_jobs row is the truth, a missing manifest row never
// stops a job from running.

// PackageManifest is one signed-for task bundle.
type PackageManifest struct {
	JobID        string
	BundleFile   string // absolute path of the archived bundle file
	ExportedAt   time.Time
	ReceivedAt   time.Time
	BundleSHA256 string
	MountIDs     []string
	// Scope is where the bundle came from (v0.25.0, #8): "agent"
	// for a whole-Agent export, "task" for a per-task export.
	// Empty on rows written before v49 reads as "agent".
	Scope string
}

// SaveManifest upserts one manifest row.
func (db *DB) SaveManifest(m *PackageManifest) error {
	_, err := db.saveManifest(m, false)
	return err
}

// SaveManifestIfNewer upserts one manifest row, but only when the
// incoming bundle is not older than the one already recorded
// (#8: an old bundle must never silently roll a newer task back).
// It reports whether the row was written; a refused (older) bundle
// is not an error at this layer — the caller turns it into a
// clear rejection.
func (db *DB) SaveManifestIfNewer(m *PackageManifest) (bool, error) {
	return db.saveManifest(m, true)
}

func (db *DB) saveManifest(m *PackageManifest, ifNewer bool) (bool, error) {
	if ifNewer {
		if old, err := db.GetManifest(m.JobID); err == nil && !old.ExportedAt.IsZero() {
			if m.ExportedAt.Before(old.ExportedAt) {
				return false, nil
			}
		} else if err != nil && err != sql.ErrNoRows {
			return false, fmt.Errorf("cache: save manifest: %w", err)
		}
	}
	mountIDs, err := json.Marshal(m.MountIDs)
	if err != nil {
		return false, fmt.Errorf("cache: save manifest: %w", err)
	}
	scope := m.Scope
	if scope == "" {
		scope = "agent"
	}
	if _, err := db.SQL.Exec(`INSERT INTO package_manifests
		(job_id, bundle_file, exported_at, received_at, bundle_sha256, mount_ids, scope)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(job_id) DO UPDATE SET
			bundle_file=excluded.bundle_file, exported_at=excluded.exported_at,
			received_at=excluded.received_at, bundle_sha256=excluded.bundle_sha256,
			mount_ids=excluded.mount_ids, scope=excluded.scope`,
		m.JobID, m.BundleFile, m.ExportedAt.UTC().Format(time.RFC3339),
		m.ReceivedAt.UTC().Format(time.RFC3339), m.BundleSHA256, string(mountIDs), scope); err != nil {
		return false, fmt.Errorf("cache: save manifest: %w", err)
	}
	return true, nil
}

// GetManifest returns one manifest row, or sql.ErrNoRows.
func (db *DB) GetManifest(jobID string) (*PackageManifest, error) {
	var m PackageManifest
	var exported, received, mountIDs string
	err := db.SQL.QueryRow(`SELECT job_id, bundle_file, exported_at, received_at,
		bundle_sha256, mount_ids, scope FROM package_manifests WHERE job_id = ?`, jobID).
		Scan(&m.JobID, &m.BundleFile, &exported, &received, &m.BundleSHA256, &mountIDs, &m.Scope)
	if err != nil {
		return nil, err
	}
	m.ExportedAt, _ = time.Parse(time.RFC3339, exported)
	m.ReceivedAt, _ = time.Parse(time.RFC3339, received)
	if err := json.Unmarshal([]byte(mountIDs), &m.MountIDs); err != nil {
		return nil, fmt.Errorf("cache: manifest %s: bad mount_ids: %w", jobID, err)
	}
	return &m, nil
}

// ListManifests returns every manifest row in job order.
func (db *DB) ListManifests() ([]*PackageManifest, error) {
	rows, err := db.SQL.Query(`SELECT job_id, bundle_file, exported_at, received_at,
		bundle_sha256, mount_ids, scope FROM package_manifests ORDER BY job_id`)
	if err != nil {
		return nil, fmt.Errorf("cache: list manifests: %w", err)
	}
	defer rows.Close()
	out := []*PackageManifest{}
	for rows.Next() {
		var m PackageManifest
		var exported, received, mountIDs string
		if err := rows.Scan(&m.JobID, &m.BundleFile, &exported, &received, &m.BundleSHA256, &mountIDs, &m.Scope); err != nil {
			return nil, err
		}
		m.ExportedAt, _ = time.Parse(time.RFC3339, exported)
		m.ReceivedAt, _ = time.Parse(time.RFC3339, received)
		if err := json.Unmarshal([]byte(mountIDs), &m.MountIDs); err != nil {
			return nil, fmt.Errorf("cache: manifest %s: bad mount_ids: %w", m.JobID, err)
		}
		out = append(out, &m)
	}
	return out, rows.Err()
}

// DeleteManifest removes one manifest row. Missing rows are not an error.
func (db *DB) DeleteManifest(jobID string) error {
	_, err := db.SQL.Exec(`DELETE FROM package_manifests WHERE job_id = ?`, jobID)
	return err
}

// PendingCleanup is one file whose deletion was promised but failed.
// Retry discipline (v0.25.0, B9): every failed attempt bumps
// Attempts and pushes NextRetryAt out by an exponential backoff
// (1h, 2h, 4h … capped at 24h); a row older than MaxAge is dropped
// (and logged) instead of occupying a row forever. A row whose
// NextRetryAt is still in the future is skipped, not retried.
type PendingCleanup struct {
	JobID     string
	Path      string
	Reason    string
	CreatedAt time.Time
	// Attempts is how many deletions have failed for this file.
	Attempts int
	// NextRetryAt is when the next attempt is due (zero = due now).
	NextRetryAt time.Time
	// ExpiresAt is when the row is dropped as too old (zero on
	// rows written before v50: treated as CreatedAt + MaxAge).
	ExpiresAt time.Time
}

// PendingCleanupMaxAge is how long an undeletable file stays
// queued before it is dropped (and logged) as hopeless.
const PendingCleanupMaxAge = 30 * 24 * time.Hour

// PendingCleanupMaxBackoff caps the exponential retry backoff.
const PendingCleanupMaxBackoff = 24 * time.Hour

// PendingCleanupBackoff returns the wait after the nth failed
// attempt: 1h, 2h, 4h, … capped at PendingCleanupMaxBackoff.
func PendingCleanupBackoff(attempts int) time.Duration {
	d := time.Hour
	for i := 1; i < attempts && d < PendingCleanupMaxBackoff; i++ {
		d *= 2
	}
	if d > PendingCleanupMaxBackoff {
		d = PendingCleanupMaxBackoff
	}
	return d
}

// SavePendingCleanup records a file to retry deleting later. A
// re-save of the same (job, path) only refreshes the reason: the
// attempt count, next-retry time and expiry are preserved, so a
// file that keeps failing cannot reset its own backoff or
// retention by being re-queued.
func (db *DB) SavePendingCleanup(jobID, path, reason string) error {
	now := time.Now().UTC()
	if _, err := db.SQL.Exec(`INSERT INTO pending_cleanups (job_id, path, reason, created_at,
			attempts, next_retry_at, expires_at)
		VALUES (?, ?, ?, ?, 0, '', ?)
		ON CONFLICT(job_id, path) DO UPDATE SET reason=excluded.reason`,
		jobID, path, reason, now.Format(time.RFC3339),
		now.Add(PendingCleanupMaxAge).Format(time.RFC3339)); err != nil {
		return fmt.Errorf("cache: save pending cleanup: %w", err)
	}
	return nil
}

// ListPendingCleanups returns every pending cleanup, oldest first.
func (db *DB) ListPendingCleanups() ([]*PendingCleanup, error) {
	rows, err := db.SQL.Query(`SELECT job_id, path, reason, created_at,
		attempts, next_retry_at, expires_at
		FROM pending_cleanups ORDER BY created_at`)
	if err != nil {
		return nil, fmt.Errorf("cache: list pending cleanups: %w", err)
	}
	defer rows.Close()
	out := []*PendingCleanup{}
	for rows.Next() {
		var c PendingCleanup
		var created, nextRetry, expires string
		if err := rows.Scan(&c.JobID, &c.Path, &c.Reason, &created,
			&c.Attempts, &nextRetry, &expires); err != nil {
			return nil, err
		}
		c.CreatedAt, _ = time.Parse(time.RFC3339, created)
		c.NextRetryAt, _ = time.Parse(time.RFC3339, nextRetry)
		c.ExpiresAt, _ = time.Parse(time.RFC3339, expires)
		if c.ExpiresAt.IsZero() {
			c.ExpiresAt = c.CreatedAt.Add(PendingCleanupMaxAge)
		}
		out = append(out, &c)
	}
	return out, rows.Err()
}

// BumpPendingCleanup records one failed retry: attempts +1 and
// the next retry pushed out by the backoff. It returns the new
// attempt count.
func (db *DB) BumpPendingCleanup(jobID, path string, attempts int) (int, error) {
	next := attempts + 1
	nextRetry := time.Now().UTC().Add(PendingCleanupBackoff(next))
	if _, err := db.SQL.Exec(`UPDATE pending_cleanups
		SET attempts = ?, next_retry_at = ? WHERE job_id = ? AND path = ?`,
		next, nextRetry.Format(time.RFC3339), jobID, path); err != nil {
		return 0, fmt.Errorf("cache: bump pending cleanup: %w", err)
	}
	return next, nil
}

// DeletePendingCleanup removes one pending-cleanup row.
func (db *DB) DeletePendingCleanup(jobID, path string) error {
	_, err := db.SQL.Exec(`DELETE FROM pending_cleanups WHERE job_id = ? AND path = ?`, jobID, path)
	return err
}

// DeleteJobRecords removes one job's rows — the job row, its run
// records (+ items) and its manifest row — in a single
// transaction (B8): either all of them go, or none do, so a
// failed delete can never leave "job gone, the rest still there".
// The bundle file and mounts are handled by the caller, before
// this call; the job row is the last thing to go.
func (db *DB) DeleteJobRecords(jobID string) error {
	tx, err := db.SQL.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, q := range []string{
		`DELETE FROM run_items WHERE run_id IN (SELECT id FROM runs WHERE job_id = ?)`,
		`DELETE FROM runs WHERE job_id = ?`,
		`DELETE FROM package_manifests WHERE job_id = ?`,
		`DELETE FROM sync_jobs WHERE id = ?`,
	} {
		if _, err := tx.Exec(q, jobID); err != nil {
			return fmt.Errorf("cache: delete job records: %w", err)
		}
	}
	return tx.Commit()
}

// CountMountRefs counts how many OTHER jobs reference a mount
// (either side). Zero means the mount is safe to delete with the
// job being removed; anything above zero means it is shared.
func (db *DB) CountMountRefs(mountID, exceptJobID string) (int, error) {
	var n int
	err := db.SQL.QueryRow(`SELECT COUNT(*) FROM sync_jobs
		WHERE id != ? AND (src_mount = ? OR dst_mount = ?)`,
		exceptJobID, mountID, mountID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("cache: count mount refs: %w", err)
	}
	return n, nil
}

// GetSyncJob returns one saved job, or sql.ErrNoRows when it is gone.
func (db *DB) GetSyncJob(id string) (*domain.SyncJob, error) {
	jobs, err := db.ListSyncJobs()
	if err != nil {
		return nil, err
	}
	for _, j := range jobs {
		if j.ID == id {
			return j, nil
		}
	}
	return nil, sql.ErrNoRows
}
