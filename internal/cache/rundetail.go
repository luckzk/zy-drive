// SPDX-License-Identifier: MPL-2.0
package cache

import (
	"database/sql"
	"fmt"
	"time"
)

// rundetail.go persists per-run panel detail (v0.72.39) and the
// last scan snapshot+plan per job. Both are opaque JSON strings
// here: the progress shape belongs to agentapi and the plan
// shape to the sync engine, and cache must not import either
// (agentapi's server imports cache).

// SaveRunDetail upserts one run's progress JSON.
func (db *DB) SaveRunDetail(runID, jobID, progressJSON string) error {
	if runID == "" || jobID == "" {
		return nil
	}
	_, err := db.SQL.Exec(`INSERT INTO run_details (run_id, job_id, progress_json, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(run_id) DO UPDATE SET job_id=excluded.job_id,
			progress_json=excluded.progress_json, updated_at=excluded.updated_at`,
		runID, jobID, progressJSON, time.Now().UTC().Format(time.RFC3339))
	if err != nil {
		return fmt.Errorf("cache: save run detail: %w", err)
	}
	return nil
}

// GetRunDetail returns one run's progress JSON.
func (db *DB) GetRunDetail(runID string) (string, bool, error) {
	var s string
	err := db.SQL.QueryRow(`SELECT progress_json FROM run_details WHERE run_id = ?`, runID).Scan(&s)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("cache: get run detail: %w", err)
	}
	return s, true, nil
}

// LatestRunDetail returns the most recently updated detail of a
// job (the panel's default view when nothing is live).
func (db *DB) LatestRunDetail(jobID string) (string, bool, error) {
	var s string
	err := db.SQL.QueryRow(`SELECT progress_json FROM run_details
		WHERE job_id = ? ORDER BY updated_at DESC LIMIT 1`, jobID).Scan(&s)
	if err == sql.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("cache: latest run detail: %w", err)
	}
	return s, true, nil
}

// SyncSnapshotRow is one stored scan snapshot+plan.
type SyncSnapshotRow struct {
	JobID       string
	Fingerprint string
	PlanJSON    string
	SrcJSON     string
	DstJSON     string
	ScannedAt   time.Time
	Outcome     string // "" | completed | failed | cancelled | interrupted
}

// SaveSyncSnapshot upserts a job's snapshot. A fingerprint
// change clears the completed-item marks (they belong to the
// old settings' plan); same fingerprint keeps them, so an
// editor re-preview does not resurrect already-copied files.
func (db *DB) SaveSyncSnapshot(row *SyncSnapshotRow) error {
	var oldFP string
	err := db.SQL.QueryRow(`SELECT fingerprint FROM sync_snapshots WHERE job_id = ?`, row.JobID).Scan(&oldFP)
	if err != nil && err != sql.ErrNoRows {
		return fmt.Errorf("cache: save snapshot: %w", err)
	}
	if err == nil && oldFP != row.Fingerprint {
		if _, err := db.SQL.Exec(`DELETE FROM sync_snapshot_done WHERE job_id = ?`, row.JobID); err != nil {
			return fmt.Errorf("cache: save snapshot clear done: %w", err)
		}
	}
	_, err = db.SQL.Exec(`INSERT INTO sync_snapshots (job_id, fingerprint, plan_json, src_json, dst_json, scanned_at, outcome)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(job_id) DO UPDATE SET fingerprint=excluded.fingerprint,
			plan_json=excluded.plan_json, src_json=excluded.src_json,
			dst_json=excluded.dst_json, scanned_at=excluded.scanned_at,
			outcome=excluded.outcome`,
		row.JobID, row.Fingerprint, row.PlanJSON, row.SrcJSON, row.DstJSON,
		row.ScannedAt.UTC().Format(time.RFC3339), row.Outcome)
	if err != nil {
		return fmt.Errorf("cache: save snapshot: %w", err)
	}
	return nil
}

// GetSyncSnapshot loads a job's stored snapshot, if any.
func (db *DB) GetSyncSnapshot(jobID string) (*SyncSnapshotRow, bool, error) {
	var r SyncSnapshotRow
	var scanned string
	err := db.SQL.QueryRow(`SELECT job_id, fingerprint, plan_json, src_json, dst_json, scanned_at, outcome
		FROM sync_snapshots WHERE job_id = ?`, jobID).
		Scan(&r.JobID, &r.Fingerprint, &r.PlanJSON, &r.SrcJSON, &r.DstJSON, &scanned, &r.Outcome)
	if err == sql.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("cache: get snapshot: %w", err)
	}
	r.ScannedAt, _ = time.Parse(time.RFC3339, scanned)
	return &r, true, nil
}

// SetSnapshotOutcome records how the run against the stored
// snapshot ended; a completed outcome blocks reuse (the next
// start must rescan to see new changes).
func (db *DB) SetSnapshotOutcome(jobID, outcome string) error {
	_, err := db.SQL.Exec(`UPDATE sync_snapshots SET outcome = ? WHERE job_id = ?`, outcome, jobID)
	if err != nil {
		return fmt.Errorf("cache: set snapshot outcome: %w", err)
	}
	return nil
}

// MarkSnapshotItemDone records one plan item completed against
// the stored snapshot.
func (db *DB) MarkSnapshotItemDone(jobID, path, action string, size int64) error {
	_, err := db.SQL.Exec(`INSERT OR IGNORE INTO sync_snapshot_done (job_id, path, action, size)
		VALUES (?, ?, ?, ?)`, jobID, path, action, size)
	if err != nil {
		return fmt.Errorf("cache: mark snapshot done: %w", err)
	}
	return nil
}

// SnapshotDoneKey identifies a completed plan item.
type SnapshotDoneKey struct {
	Path   string
	Action string
	Size   int64
}

// ListSnapshotDone returns the completed-item set of a job.
func (db *DB) ListSnapshotDone(jobID string) (map[SnapshotDoneKey]bool, error) {
	rows, err := db.SQL.Query(`SELECT path, action, size FROM sync_snapshot_done WHERE job_id = ?`, jobID)
	if err != nil {
		return nil, fmt.Errorf("cache: list snapshot done: %w", err)
	}
	defer rows.Close()
	out := map[SnapshotDoneKey]bool{}
	for rows.Next() {
		var k SnapshotDoneKey
		if err := rows.Scan(&k.Path, &k.Action, &k.Size); err != nil {
			return nil, fmt.Errorf("cache: list snapshot done: %w", err)
		}
		out[k] = true
	}
	return out, rows.Err()
}
