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
}

// SaveManifest upserts one manifest row.
func (db *DB) SaveManifest(m *PackageManifest) error {
	mountIDs, err := json.Marshal(m.MountIDs)
	if err != nil {
		return fmt.Errorf("cache: save manifest: %w", err)
	}
	if _, err := db.SQL.Exec(`INSERT INTO package_manifests
		(job_id, bundle_file, exported_at, received_at, bundle_sha256, mount_ids)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(job_id) DO UPDATE SET
			bundle_file=excluded.bundle_file, exported_at=excluded.exported_at,
			received_at=excluded.received_at, bundle_sha256=excluded.bundle_sha256,
			mount_ids=excluded.mount_ids`,
		m.JobID, m.BundleFile, m.ExportedAt.UTC().Format(time.RFC3339),
		m.ReceivedAt.UTC().Format(time.RFC3339), m.BundleSHA256, string(mountIDs)); err != nil {
		return fmt.Errorf("cache: save manifest: %w", err)
	}
	return nil
}

// GetManifest returns one manifest row, or sql.ErrNoRows.
func (db *DB) GetManifest(jobID string) (*PackageManifest, error) {
	var m PackageManifest
	var exported, received, mountIDs string
	err := db.SQL.QueryRow(`SELECT job_id, bundle_file, exported_at, received_at,
		bundle_sha256, mount_ids FROM package_manifests WHERE job_id = ?`, jobID).
		Scan(&m.JobID, &m.BundleFile, &exported, &received, &m.BundleSHA256, &mountIDs)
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
		bundle_sha256, mount_ids FROM package_manifests ORDER BY job_id`)
	if err != nil {
		return nil, fmt.Errorf("cache: list manifests: %w", err)
	}
	defer rows.Close()
	out := []*PackageManifest{}
	for rows.Next() {
		var m PackageManifest
		var exported, received, mountIDs string
		if err := rows.Scan(&m.JobID, &m.BundleFile, &exported, &received, &m.BundleSHA256, &mountIDs); err != nil {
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
type PendingCleanup struct {
	JobID     string
	Path      string
	Reason    string
	CreatedAt time.Time
}

// SavePendingCleanup records a file to retry deleting later.
func (db *DB) SavePendingCleanup(jobID, path, reason string) error {
	if _, err := db.SQL.Exec(`INSERT INTO pending_cleanups (job_id, path, reason, created_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(job_id, path) DO UPDATE SET reason=excluded.reason,
			created_at=excluded.created_at`,
		jobID, path, reason, time.Now().UTC().Format(time.RFC3339)); err != nil {
		return fmt.Errorf("cache: save pending cleanup: %w", err)
	}
	return nil
}

// ListPendingCleanups returns every pending cleanup, oldest first.
func (db *DB) ListPendingCleanups() ([]*PendingCleanup, error) {
	rows, err := db.SQL.Query(`SELECT job_id, path, reason, created_at
		FROM pending_cleanups ORDER BY created_at`)
	if err != nil {
		return nil, fmt.Errorf("cache: list pending cleanups: %w", err)
	}
	defer rows.Close()
	out := []*PendingCleanup{}
	for rows.Next() {
		var c PendingCleanup
		var created string
		if err := rows.Scan(&c.JobID, &c.Path, &c.Reason, &created); err != nil {
			return nil, err
		}
		c.CreatedAt, _ = time.Parse(time.RFC3339, created)
		out = append(out, &c)
	}
	return out, rows.Err()
}

// DeletePendingCleanup removes one pending-cleanup row.
func (db *DB) DeletePendingCleanup(jobID, path string) error {
	_, err := db.SQL.Exec(`DELETE FROM pending_cleanups WHERE job_id = ? AND path = ?`, jobID, path)
	return err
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
